package smtpserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/pilat/tripflare/internal/store"
)

const (
	maxConnections     = 16
	readTimeout        = 30 * time.Second
	writeTimeout       = 10 * time.Second
	connectionLifetime = 2 * time.Minute
	shutdownGrace      = 2 * time.Second
	backendTimeout     = 5 * time.Second
	inboxIDLength      = 32
)

var (
	errMailboxUnavailable = &smtp.SMTPError{
		Code:         550,
		EnhancedCode: smtp.EnhancedCode{5, 1, 1},
		Message:      "Mailbox unavailable",
	}
	errMailboxFull = &smtp.SMTPError{
		Code:         552,
		EnhancedCode: smtp.EnhancedCode{5, 2, 2},
		Message:      "Mailbox full",
	}
	errTemporaryFailure = &smtp.SMTPError{
		Code:         451,
		EnhancedCode: smtp.EnhancedCode{4, 3, 0},
		Message:      "Temporary delivery failure",
	}
	errInvalidMessage = &smtp.SMTPError{
		Code:         554,
		EnhancedCode: smtp.EnhancedCode{5, 6, 0},
		Message:      "Invalid message format",
	}
	errMailInProgress = &smtp.SMTPError{
		Code:         503,
		EnhancedCode: smtp.EnhancedCode{5, 5, 1},
		Message:      "Mail transaction already in progress",
	}
)

type Service interface {
	ListenAndServe(ctx context.Context) error
}

type Backend interface {
	InboxExists(ctx context.Context, id string) (bool, error)
	DeliverMail(ctx context.Context, id string, msg store.MailMessage) error
}

type svc struct {
	domain    string
	addr      string
	tlsConfig *tls.Config
	maxBytes  int64
	backend   Backend
}

var _ Service = (*svc)(nil)

type session struct {
	server   *svc
	from     string
	inbox    string
	received bool
}

var _ smtp.Session = (*session)(nil)

func New(domain, addr string, tlsConfig *tls.Config, maxBytes int64, backend Backend) Service {
	return &svc{
		domain:    strings.TrimSuffix(domain, "."),
		addr:      addr,
		tlsConfig: tlsConfig,
		maxBytes:  maxBytes,
		backend:   backend,
	}
}

func (s *svc) ListenAndServe(ctx context.Context) error {
	var config net.ListenConfig

	listener, err := config.Listen(ctx, "tcp", s.addr)
	if err != nil {
		return fmt.Errorf("listen smtp: %w", err)
	}

	return s.serve(ctx, listener)
}

func (s *session) Mail(from string, options *smtp.MailOptions) error {
	if s.received {
		return errMailInProgress
	}

	if options.Size > s.server.maxBytes {
		return smtp.ErrDataTooLarge
	}

	s.from = from
	s.received = true

	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	id, domain, ok := strings.Cut(to, "@")
	if !ok || !s.server.localDomain(domain) || !validInboxID(id) {
		return errMailboxUnavailable
	}

	ctx, cancel := context.WithTimeout(context.Background(), backendTimeout)
	defer cancel()

	exists, err := s.server.backend.InboxExists(ctx, id)
	if err != nil {
		return errTemporaryFailure
	}

	if !exists {
		return errMailboxUnavailable
	}

	s.inbox = id

	return nil
}

func (s *session) Data(reader io.Reader) error {
	// Read through the transaction terminator before consulting the envelope.
	// A BDAT abort may reset the envelope while its reader is still running.
	raw, err := io.ReadAll(io.LimitReader(reader, s.server.maxBytes+1))
	if errors.Is(err, smtp.ErrDataTooLarge) || int64(len(raw)) > s.server.maxBytes {
		return smtp.ErrDataTooLarge
	}

	if err != nil {
		return errTemporaryFailure
	}

	msg, err := parseMessage(raw, s.from)
	if err != nil {
		return errInvalidMessage
	}

	ctx, cancel := context.WithTimeout(context.Background(), backendTimeout)
	defer cancel()

	switch err := s.server.backend.DeliverMail(ctx, s.inbox, msg); {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrInboxNotFound):
		return errMailboxUnavailable
	case errors.Is(err, store.ErrInboxFull):
		return errMailboxFull
	case errors.Is(err, store.ErrMailTooLarge):
		return smtp.ErrDataTooLarge
	default:
		return errTemporaryFailure
	}
}

func (s *session) Reset() {
	s.from = ""
	s.inbox = ""
	s.received = false
}

func (*session) Logout() error { return nil }

func (s *svc) serve(ctx context.Context, rawListener net.Listener) error {
	listener := &cappedListener{Listener: rawListener, conns: make(map[*cappedConn]struct{})}
	server := smtp.NewServer(smtp.BackendFunc(func(*smtp.Conn) (smtp.Session, error) {
		return &session{server: s}, nil
	}))
	server.Domain = s.domain
	server.TLSConfig = s.tlsConfig
	server.MaxRecipients = 1
	server.MaxMessageBytes = s.maxBytes
	server.ReadTimeout = readTimeout
	server.WriteTimeout = writeTimeout
	// Library logs can contain remote addresses and text derived from client input.
	server.ErrorLog = log.New(io.Discard, "", 0)

	stopped := make(chan struct{})

	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()
		case <-stopped:
		}
	}()

	serveErr := server.Serve(listener)

	close(stopped)

	// Wait to call Shutdown until Serve can no longer register a new connection.
	forceClose := time.AfterFunc(shutdownGrace, listener.closeConnections)
	defer forceClose.Stop()

	shutdownErr := server.Shutdown(context.Background())

	if serveErr != nil && !errors.Is(serveErr, net.ErrClosed) {
		return fmt.Errorf("serve smtp: %w", serveErr)
	}

	if shutdownErr != nil && !errors.Is(shutdownErr, net.ErrClosed) {
		return fmt.Errorf("shut down smtp: %w", shutdownErr)
	}

	return nil
}

// SMTPUTF8 is disabled. Compare only ASCII domain names, including IDNA A-labels.
func (s *svc) localDomain(domain string) bool {
	for i := range len(domain) {
		if domain[i] >= 128 {
			return false
		}
	}

	return strings.EqualFold(domain, s.domain)
}

func validInboxID(id string) bool {
	return len(id) == inboxIDLength && strings.IndexFunc(id, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	}) == -1
}
