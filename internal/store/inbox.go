package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

const (
	MaxInboxesPerOwner  = 10
	MaxMessagesPerInbox = 50
	MaxFromBytes        = 512
	MaxSubjectBytes     = 2048
	MaxBodyBytes        = 64 << 10

	// Evaluate expiry inside the statement, including after any wait for the connection.
	currentMillis = "CAST(ROUND(unixepoch('subsec') * 1000) AS INTEGER)"
)

var (
	ErrInboxNotFound = errors.New("inbox not found")
	ErrInboxFull     = errors.New("inbox quota reached")
	ErrMailTooLarge  = errors.New("mail exceeds field size limits")
)

type Inbox struct {
	ID        string    `json:"id"`
	Owner     string    `json:"-"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type MailMessage struct {
	ID         int64     `json:"id"`
	From       string    `json:"from"`
	Subject    string    `json:"subject"`
	Body       string    `json:"body"`
	ReceivedAt time.Time `json:"received_at"`
}

type InboxStore interface {
	CreateInbox(ctx context.Context, owner string, ttl time.Duration) (Inbox, error)
	ListInboxes(ctx context.Context, owner string) ([]Inbox, error)
	InboxExists(ctx context.Context, id string) (bool, error)
	ListMail(ctx context.Context, owner, id string) ([]MailMessage, error)
	DeleteInbox(ctx context.Context, owner, id string) error
	DeliverMail(ctx context.Context, id string, msg MailMessage) error
}

func (s *svc) CreateInbox(ctx context.Context, owner string, ttl time.Duration) (Inbox, error) {
	if owner == "" || ttl < time.Millisecond {
		return Inbox{}, errors.New("inbox requires an owner and positive millisecond TTL")
	}

	var key [16]byte
	rand.Read(key[:])
	id := hex.EncodeToString(key[:])

	var created, expires int64

	err := s.db.QueryRowContext(ctx, `INSERT INTO inboxes (id, owner, created_ms, expires_ms)
		SELECT ?, ?, `+currentMillis+`, `+currentMillis+` + ?
		WHERE (SELECT count(*) FROM inboxes WHERE owner = ? AND expires_ms > `+currentMillis+`) < ?
		RETURNING created_ms, expires_ms`, id, owner, ttl.Milliseconds(), owner, MaxInboxesPerOwner).Scan(&created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return Inbox{}, ErrInboxFull
	}

	if err != nil {
		return Inbox{}, fmt.Errorf("create inbox: %w", err)
	}

	return Inbox{
		ID:        id,
		Owner:     owner,
		CreatedAt: time.UnixMilli(created).UTC(),
		ExpiresAt: time.UnixMilli(expires).UTC(),
	}, nil
}

func (s *svc) ListInboxes(ctx context.Context, owner string) ([]Inbox, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, created_ms, expires_ms FROM inboxes
		WHERE owner = ? AND expires_ms > `+currentMillis+` ORDER BY created_ms DESC, id`, owner)
	if err != nil {
		return nil, fmt.Errorf("list inboxes: %w", err)
	}
	defer rows.Close()

	result := []Inbox{}

	for rows.Next() {
		inbox := Inbox{Owner: owner}

		var created, expires int64
		if err := rows.Scan(&inbox.ID, &created, &expires); err != nil {
			return nil, fmt.Errorf("scan inbox: %w", err)
		}

		inbox.CreatedAt = time.UnixMilli(created).UTC()
		inbox.ExpiresAt = time.UnixMilli(expires).UTC()
		result = append(result, inbox)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate inboxes: %w", err)
	}

	return result, nil
}

func (s *svc) InboxExists(ctx context.Context, id string) (bool, error) {
	var exists bool

	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inboxes WHERE id = ? AND expires_ms > `+currentMillis+`)`,
		id).
		Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check inbox: %w", err)
	}

	return exists, nil
}

func (s *svc) ListMail(ctx context.Context, owner, id string) ([]MailMessage, error) {
	// LEFT JOIN distinguishes an empty owned inbox (one empty row) from a missing inbox (no rows).
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(m.id, 0), COALESCE(m.sender, ''), COALESCE(m.subject, ''),
		COALESCE(m.body, ''), COALESCE(m.received_ms, 0) FROM inboxes i LEFT JOIN mail_messages m ON i.id = m.inbox_id
		WHERE i.id = ? AND i.owner = ? AND i.expires_ms > `+currentMillis+` ORDER BY m.id DESC`, id, owner)
	if err != nil {
		return nil, fmt.Errorf("list mail: %w", err)
	}
	defer rows.Close()

	var result []MailMessage

	for rows.Next() {
		var (
			m        MailMessage
			received int64
		)
		if err := rows.Scan(&m.ID, &m.From, &m.Subject, &m.Body, &received); err != nil {
			return nil, fmt.Errorf("scan mail: %w", err)
		}

		if m.ID == 0 {
			return []MailMessage{}, nil
		}

		m.ReceivedAt = time.UnixMilli(received).UTC()
		result = append(result, m)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate mail: %w", err)
	}

	if result == nil {
		return nil, ErrInboxNotFound
	}

	return result, nil
}

func (s *svc) DeleteInbox(ctx context.Context, owner, id string) error {
	var deleted string

	err := s.db.QueryRowContext(ctx, `DELETE FROM inboxes WHERE owner = ? AND id = ?
		AND expires_ms > `+currentMillis+` RETURNING id`, owner, id).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInboxNotFound
	}

	if err != nil {
		return fmt.Errorf("delete inbox: %w", err)
	}

	return nil
}

// DeliverMail rechecks expiry and quota at the point of insertion.
func (s *svc) DeliverMail(ctx context.Context, id string, msg MailMessage) error {
	if len(msg.From) > MaxFromBytes || len(msg.Subject) > MaxSubjectBytes || len(msg.Body) > MaxBodyBytes {
		return ErrMailTooLarge
	}

	var inserted int64

	err := s.db.QueryRowContext(ctx, `INSERT INTO mail_messages (inbox_id, sender, subject, body, received_ms)
		SELECT id, ?, ?, ?, `+currentMillis+` FROM inboxes WHERE id = ? AND expires_ms > `+currentMillis+`
		AND (SELECT count(*) FROM mail_messages WHERE inbox_id = ?) < ? RETURNING id`,
		msg.From, msg.Subject, msg.Body, id, id, MaxMessagesPerInbox).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) {
		exists, checkErr := s.InboxExists(ctx, id)
		if checkErr != nil {
			return checkErr
		}

		if exists {
			return ErrInboxFull
		}

		return ErrInboxNotFound
	}

	if err != nil {
		return fmt.Errorf("deliver mail: %w", err)
	}

	return nil
}
