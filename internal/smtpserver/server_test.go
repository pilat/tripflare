package smtpserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	stdsmtp "net/smtp"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pilat/tripflare/internal/store"
)

const (
	inboxID   = "0123456789abcdef0123456789abcdef"
	address   = inboxID + "@example.com"
	mailFrom  = "MAIL FROM:<envelope@example.net>"
	recipient = "RCPT TO:<" + address + ">"
)

type mailboxBackend struct {
	delivered   chan store.MailMessage
	deliveryErr error
}

func (*mailboxBackend) InboxExists(_ context.Context, id string) (bool, error) {
	return id == inboxID, nil
}

func (b *mailboxBackend) DeliverMail(_ context.Context, id string, msg store.MailMessage) error {
	if id != inboxID {
		return store.ErrInboxNotFound
	}

	if b.deliveryErr != nil {
		return b.deliveryErr
	}

	b.delivered <- msg

	return nil
}

func TestLocalDomain(t *testing.T) {
	server := &svc{domain: "inbox.test"}
	require.True(t, server.localDomain("INBOX.TEST"))
	require.False(t, server.localDomain("inbox.teſt"))
}

func TestDeliveryOnlyToExistingLocalMailboxes(t *testing.T) {
	backend := &mailboxBackend{delivered: make(chan store.MailMessage, 1)}
	addr := serveSMTP(t, 1<<20, nil, backend)
	conn := textproto.NewConn(dialSMTP(t, addr))

	_, _, err := conn.ReadResponse(220)
	require.NoError(t, err)
	smtpCommand(t, conn, 250, "EHLO test.example")
	smtpCommand(t, conn, 250, mailFrom)
	smtpCommand(t, conn, 550, "RCPT TO:<"+inboxID+"@external.example>")
	smtpCommand(t, conn, 550, "RCPT TO:<"+strings.Repeat("a", 32)+"@example.com>")
	smtpCommand(t, conn, 550, "RCPT TO:<tracker-slug@example.com>")
	smtpCommand(t, conn, 550, "RCPT TO:<"+strings.ToUpper(inboxID)+"@example.com>")
	smtpCommand(t, conn, 250, "RCPT TO:<"+inboxID+"@EXAMPLE.COM>")
	smtpCommand(t, conn, 452, recipient)
	smtpCommand(t, conn, 503, "MAIL FROM:<>")
	smtpData(t, conn, 250, "From: Display Name <header@example.org>\r\nSubject: Example\r\n\r\nHello")

	want := store.MailMessage{From: "header@example.org", Subject: "Example", Body: "Hello"}
	require.Equal(t, want, <-backend.delivered)
}

func TestSMTPMessageSize(t *testing.T) {
	const maxBytes = 128

	backend := &mailboxBackend{delivered: make(chan store.MailMessage, 1)}
	addr := serveSMTP(t, maxBytes, nil, backend)
	conn := textproto.NewConn(dialSMTP(t, addr))

	_, _, err := conn.ReadResponse(220)
	require.NoError(t, err)
	require.Contains(t, smtpCommand(t, conn, 250, "EHLO test.example"), "SIZE 128")
	smtpCommand(t, conn, 552, mailFrom+" SIZE=129")
	smtpCommand(t, conn, 250, mailFrom)
	smtpCommand(t, conn, 250, recipient)
	smtpData(t, conn, 552, "\r\n"+strings.Repeat("x", maxBytes-3))
	require.Empty(t, backend.delivered)

	smtpCommand(t, conn, 250, mailFrom)
	smtpCommand(t, conn, 250, recipient)
	smtpData(t, conn, 250, "\r\n"+strings.Repeat("x", maxBytes-4))
	require.Len(t, (<-backend.delivered).Body, maxBytes-4)
}

func TestMailDeliveryFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{name: "expired after RCPT", err: store.ErrInboxNotFound, code: 550},
		{name: "full", err: store.ErrInboxFull, code: 552},
		{name: "unexpected", err: errors.New("user-private backend detail"), code: 451},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &mailboxBackend{deliveryErr: tc.err}
			addr := serveSMTP(t, 1<<20, nil, backend)
			conn := textproto.NewConn(dialSMTP(t, addr))

			_, _, err := conn.ReadResponse(220)
			require.NoError(t, err)
			smtpCommand(t, conn, 250, "EHLO test.example")
			smtpCommand(t, conn, 250, mailFrom)
			smtpCommand(t, conn, 250, recipient)
			require.NotContains(t, smtpData(t, conn, tc.code, "\r\nhi"), tc.err.Error())
		})
	}
}

func TestBDATReset(t *testing.T) {
	backend := &mailboxBackend{delivered: make(chan store.MailMessage, 1)}
	addr := serveSMTP(t, 1<<20, nil, backend)
	wire := dialSMTP(t, addr)
	conn := textproto.NewConn(wire)

	_, _, err := conn.ReadResponse(220)
	require.NoError(t, err)
	smtpCommand(t, conn, 250, "EHLO test.example")
	smtpCommand(t, conn, 250, mailFrom)
	smtpCommand(t, conn, 250, recipient)

	_, err = io.WriteString(wire, "BDAT 4\r\ndata")
	require.NoError(t, err)

	_, _, err = conn.ReadResponse(250)
	require.NoError(t, err)
	smtpCommand(t, conn, 250, "RSET")
	smtpCommand(t, conn, 250, "MAIL FROM:<>")
	smtpCommand(t, conn, 250, recipient)

	_, err = io.WriteString(wire, "BDAT 7 LAST\r\n\r\nhello")
	require.NoError(t, err)

	_, _, err = conn.ReadResponse(250)
	require.NoError(t, err)
	require.Equal(t, store.MailMessage{Body: "hello"}, <-backend.delivered)
}

func TestBDATShortFinalChunkIsNotDelivered(t *testing.T) {
	backend := &mailboxBackend{delivered: make(chan store.MailMessage, 1)}
	addr := serveSMTP(t, 1<<20, nil, backend)
	wire := dialSMTP(t, addr).(*net.TCPConn)
	conn := textproto.NewConn(wire)

	_, _, err := conn.ReadResponse(220)
	require.NoError(t, err)
	smtpCommand(t, conn, 250, "EHLO test.example")
	smtpCommand(t, conn, 250, mailFrom)
	smtpCommand(t, conn, 250, recipient)

	_, err = io.WriteString(wire, "BDAT 20 LAST\r\n\r\nhello")
	require.NoError(t, err)
	require.NoError(t, wire.CloseWrite())

	_, _, err = conn.ReadResponse(554)
	require.NoError(t, err)
	require.Empty(t, backend.delivered)
}

func TestSMTPStartTLS(t *testing.T) {
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()

	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())

	backend := &mailboxBackend{delivered: make(chan store.MailMessage, 1)}
	addr := serveSMTP(t, 1<<20, fixture.TLS, backend)
	client, err := stdsmtp.NewClient(dialSMTP(t, addr), "example.com")
	require.NoError(t, err)

	require.NoError(t, client.StartTLS(&tls.Config{RootCAs: roots, ServerName: "example.com"}))
	state, ok := client.TLSConnectionState()
	require.True(t, ok)
	require.NotEmpty(t, state.VerifiedChains)
	require.NoError(t, client.Mail("sender@example.net"))
	require.NoError(t, client.Rcpt(address))
	writer, err := client.Data()
	require.NoError(t, err)

	_, err = io.WriteString(writer, "Subject: Over TLS\r\n\r\nHello")
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, client.Quit())
	require.Equal(t, "Over TLS", (<-backend.delivered).Subject)
}

func TestSMTPConnectionCap(t *testing.T) {
	addr := serveSMTP(t, 1<<20, nil, &mailboxBackend{})

	var first *textproto.Conn

	for range maxConnections {
		conn := textproto.NewConn(dialSMTP(t, addr))
		_, _, err := conn.ReadResponse(220)
		require.NoError(t, err)

		if first == nil {
			first = conn
		}
	}

	overCap := textproto.NewConn(dialSMTP(t, addr))
	_, _, err := overCap.ReadResponse(421)
	require.NoError(t, err)
	smtpCommand(t, first, 221, "QUIT")

	_, err = first.ReadLine()
	require.ErrorIs(t, err, io.EOF)

	newConn := textproto.NewConn(dialSMTP(t, addr))
	_, _, err = newConn.ReadResponse(220)
	require.NoError(t, err)
}

func serveSMTP(t *testing.T, maxBytes int64, tlsConfig *tls.Config, backend Backend) string {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())

	var config net.ListenConfig

	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		t.Fatal(err)
	}

	server := New("example.com", listener.Addr().String(), tlsConfig, maxBytes, backend).(*svc)
	done := make(chan error, 1)

	go func() { done <- server.serve(ctx, listener) }()

	t.Cleanup(func() {
		cancel()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(4 * time.Second):
			t.Error("SMTP shutdown did not finish")
		}
	})

	return listener.Addr().String()
}

func dialSMTP(t *testing.T, addr string) net.Conn {
	t.Helper()

	dialer := net.Dialer{Timeout: 4 * time.Second}
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(4*time.Second)))

	return conn
}

func smtpCommand(t *testing.T, conn *textproto.Conn, code int, command string) string {
	t.Helper()

	require.NoError(t, conn.PrintfLine("%s", command))
	_, msg, err := conn.ReadResponse(code)
	require.NoError(t, err, command)

	return msg
}

func smtpData(t *testing.T, conn *textproto.Conn, code int, body string) string {
	t.Helper()

	smtpCommand(t, conn, 354, "DATA")
	writer := conn.DotWriter()
	_, err := io.WriteString(writer, body)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	_, msg, err := conn.ReadResponse(code)
	require.NoError(t, err)

	return msg
}
