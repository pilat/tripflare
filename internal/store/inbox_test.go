package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestInboxOwnerAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inboxes.db")
	first, err := New(path)
	require.NoError(t, err)
	ctx := t.Context()

	box, err := first.CreateInbox(ctx, "alice", time.Hour)
	require.NoError(t, err)
	require.Regexp(t, "^[0-9a-f]{32}$", box.ID)
	require.Equal(t, time.Hour, box.ExpiresAt.Sub(box.CreatedAt))

	msg := MailMessage{From: "sender@example.org", Subject: "hello", Body: "first"}
	require.NoError(t, first.DeliverMail(ctx, box.ID, msg))
	require.NoError(t, first.Close())

	s, err := New(path)
	require.NoError(t, err)

	defer s.Close()

	owned, err := s.ListInboxes(ctx, "alice")
	require.NoError(t, err)
	require.Equal(t, []Inbox{box}, owned)

	other, err := s.ListInboxes(ctx, "bob")
	require.NoError(t, err)
	require.Empty(t, other)

	_, err = s.ListMail(ctx, "bob", box.ID)
	require.ErrorIs(t, err, ErrInboxNotFound)
	require.ErrorIs(t, s.DeleteInbox(ctx, "bob", box.ID), ErrInboxNotFound)

	mail, err := s.ListMail(ctx, "alice", box.ID)
	require.NoError(t, err)
	require.Len(t, mail, 1)
	require.Equal(t, msg.Body, mail[0].Body)
	require.Equal(t, msg.Subject, mail[0].Subject)
	require.Equal(t, msg.From, mail[0].From)
	require.False(t, mail[0].ReceivedAt.IsZero())

	require.NoError(t, s.DeleteInbox(ctx, "alice", box.ID))
	exists, err := s.InboxExists(ctx, box.ID)
	require.NoError(t, err)
	require.False(t, exists)
	require.ErrorIs(t, s.DeliverMail(ctx, box.ID, msg), ErrInboxNotFound)
	assertNoMailRows(t, s)
}

func TestInboxExpiry(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()

	ctx := t.Context()

	box, err := s.CreateInbox(ctx, "alice", time.Hour)
	require.NoError(t, err)
	require.NoError(t, s.DeliverMail(ctx, box.ID, MailMessage{}))
	_, err = s.(*svc).db.ExecContext(ctx, "UPDATE inboxes SET expires_ms = 0 WHERE id = ?", box.ID)
	require.NoError(t, err)

	exists, err := s.InboxExists(ctx, box.ID)
	require.NoError(t, err)
	require.False(t, exists)

	inboxes, err := s.ListInboxes(ctx, box.Owner)
	require.NoError(t, err)
	require.Empty(t, inboxes)

	_, err = s.ListMail(ctx, box.Owner, box.ID)
	require.ErrorIs(t, err, ErrInboxNotFound)
	require.ErrorIs(t, s.DeliverMail(ctx, box.ID, MailMessage{}), ErrInboxNotFound)
	_, err = s.DeleteExpired(ctx, time.Now())
	require.NoError(t, err)
	assertNoMailRows(t, s)
}

func TestInboxQuotas(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()

	ctx := t.Context()

	box, err := s.CreateInbox(ctx, "alice", time.Hour)
	require.NoError(t, err)

	for range MaxInboxesPerOwner - 1 {
		_, err = s.CreateInbox(ctx, "alice", time.Hour)
		require.NoError(t, err)
	}

	_, err = s.CreateInbox(ctx, "alice", time.Hour)
	require.ErrorIs(t, err, ErrInboxFull)
	_, err = s.CreateInbox(ctx, "bob", time.Hour)
	require.NoError(t, err)

	empty, err := s.ListMail(ctx, "alice", box.ID)
	require.NoError(t, err)
	require.Equal(t, []MailMessage{}, empty)

	require.ErrorIs(
		t,
		s.DeliverMail(ctx, box.ID, MailMessage{Body: strings.Repeat("x", MaxBodyBytes+1)}),
		ErrMailTooLarge,
	)

	results := make(chan error, MaxMessagesPerInbox+5)
	for range cap(results) {
		go func() { results <- s.DeliverMail(ctx, box.ID, MailMessage{Body: "concurrent delivery"}) }()
	}

	success := 0

	for range cap(results) {
		err := <-results
		if err == nil {
			success++
			continue
		}

		require.ErrorIs(t, err, ErrInboxFull)
	}

	require.Equal(t, MaxMessagesPerInbox, success)

	mail, err := s.ListMail(ctx, box.Owner, box.ID)
	require.NoError(t, err)
	require.Len(t, mail, MaxMessagesPerInbox)
	require.Greater(t, mail[0].ID, mail[1].ID)
}

func assertNoMailRows(t *testing.T, s Service) {
	t.Helper()

	var count int

	err := s.(*svc).db.QueryRowContext(t.Context(), "SELECT count(*) FROM mail_messages").Scan(&count)
	require.NoError(t, err)
	require.Zero(t, count)
}
