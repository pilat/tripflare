package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pilat/tripflare/internal/config"
	"github.com/pilat/tripflare/internal/store"
)

func TestInboxAPI(t *testing.T) {
	st := newMemoryStore(t)
	t.Cleanup(func() { _ = st.Close() })

	s := newTestServerWithStore(t, st)
	s.inboxTTL = time.Hour
	s.auth = append(s.auth, config.AuthEntry{Username: "other", PasswordHash: s.auth[0].PasswordHash})

	version := inboxAPIRequest(s, http.MethodGet, pathAPIVersion, testUsername)

	var build versionResponse
	require.NoError(t, json.Unmarshal(version.Body.Bytes(), &build))
	require.Equal(t, s.domain, build.InboxDomain)

	created := inboxAPIRequest(s, http.MethodPost, pathAPIInboxes, testUsername)
	require.Equal(t, http.StatusCreated, created.Code)
	require.Equal(t, "no-store", created.Header().Get("Cache-Control"))

	var inbox inboxResponse
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &inbox))
	require.Regexp(t, "^[a-f0-9]{32}$", inbox.ID)
	require.Equal(t, inbox.ID+"@"+s.domain, inbox.Address)
	require.Equal(t, time.Hour, inbox.ExpiresAt.Sub(inbox.CreatedAt))
	require.NotContains(t, created.Body.String(), "owner")
	require.Zero(t, s.registry.SlugCount(), "creating an inbox must not create a tracker")

	path := pathAPIInboxes + "/" + inbox.ID
	response := inboxAPIRequest(s, http.MethodGet, path, testUsername)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"messages":[]`)

	payload := `<img src="https://invalid.example/pixel" onerror="alert(1)">`
	require.NoError(t, st.DeliverMail(t.Context(), inbox.ID, store.MailMessage{
		From: "sender@example.com", Subject: "Example message", Body: payload,
	}))

	response = inboxAPIRequest(s, http.MethodGet, path, testUsername)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "application/json; charset=utf-8", response.Header().Get("Content-Type"))
	require.Equal(t, "nosniff", response.Header().Get("X-Content-Type-Options"))
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	require.NotContains(t, response.Body.String(), "<img")

	var detail inboxDetailResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &detail))
	require.Len(t, detail.Messages, 1)
	require.Equal(t, payload, detail.Messages[0].Body)
	require.Equal(t, "Example message", detail.Messages[0].Subject)
	require.Equal(t, "sender@example.com", detail.Messages[0].From)
	require.False(t, detail.Messages[0].ReceivedAt.IsZero())

	second, err := st.CreateInbox(t.Context(), testUsername, time.Hour)
	require.NoError(t, err)

	response = inboxAPIRequest(s, http.MethodGet, pathAPIInboxes+"/"+second.ID, testUsername)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"messages":[]`)
	require.NotContains(t, response.Body.String(), "Example message")

	response = inboxAPIRequest(s, http.MethodGet, pathAPIInboxes, "other")
	require.Equal(t, http.StatusOK, response.Code)
	require.JSONEq(t, "[]", response.Body.String())
	response = inboxAPIRequest(s, http.MethodGet, pathAPIInboxes, testUsername)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), inbox.Address)
	require.Contains(t, response.Body.String(), second.ID)
	require.NotContains(t, response.Body.String(), "Example message")

	response = inboxAPIRequest(s, http.MethodGet, path, "")
	require.Equal(t, http.StatusUnauthorized, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	response = inboxAPIRequest(s, http.MethodGet, path, "other")
	require.Equal(t, http.StatusNotFound, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	require.NotContains(t, response.Body.String(), "Example message")
	response = inboxAPIRequest(s, http.MethodDelete, path, "other")
	require.Equal(t, http.StatusNotFound, response.Code)
	response = inboxAPIRequest(s, http.MethodDelete, path, testUsername)
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	response = inboxAPIRequest(s, http.MethodGet, path, testUsername)
	require.Equal(t, http.StatusNotFound, response.Code)
}

func TestInboxAPIExpiryAndQuota(t *testing.T) {
	st := newMemoryStore(t)
	t.Cleanup(func() { _ = st.Close() })
	s := newTestServerWithStore(t, st)
	s.inboxTTL = time.Hour

	expired, err := st.CreateInbox(t.Context(), testUsername, time.Millisecond)
	require.NoError(t, err)
	time.Sleep(time.Until(expired.ExpiresAt) + 2*time.Millisecond)

	path := pathAPIInboxes + "/" + expired.ID
	response := inboxAPIRequest(s, http.MethodGet, path, testUsername)
	require.Equal(t, http.StatusNotFound, response.Code)
	response = inboxAPIRequest(s, http.MethodDelete, path, testUsername)
	require.Equal(t, http.StatusNotFound, response.Code)

	for range store.MaxInboxesPerOwner {
		response = inboxAPIRequest(s, http.MethodPost, pathAPIInboxes, testUsername)
		require.Equal(t, http.StatusCreated, response.Code)
	}

	response = inboxAPIRequest(s, http.MethodPost, pathAPIInboxes, testUsername)
	require.Equal(t, http.StatusConflict, response.Code)
	response = inboxAPIRequest(s, http.MethodGet, pathAPIInboxes, testUsername)
	require.NotContains(t, response.Body.String(), expired.ID)
}

func TestInboxAPIDisabled(t *testing.T) {
	s := newTestServer(t)
	response := inboxAPIRequest(s, http.MethodGet, pathAPIVersion, testUsername)
	require.Equal(t, http.StatusOK, response.Code)
	require.NotContains(t, response.Body.String(), "inbox_domain")

	response = inboxAPIRequest(s, http.MethodGet, pathAPIInboxes, testUsername)
	require.Equal(t, http.StatusNotFound, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
}

func TestInboxAPIRouting(t *testing.T) {
	s := newTestServer(t)
	s.inboxTTL = time.Hour

	for _, tt := range []struct {
		name   string
		method string
		path   string
		host   string
		origin string
		status int
	}{
		{"unsupported collection method", http.MethodPut, pathAPIInboxes, s.domain, "", http.StatusMethodNotAllowed},
		{
			"unsupported inbox method", http.MethodPut, pathAPIInboxes + "/12345678901234567890123456789012",
			s.domain, "", http.StatusMethodNotAllowed,
		},
		{"invalid ID", http.MethodGet, pathAPIInboxes + "/invalid", s.domain, "", http.StatusNotFound},
		{
			"unexpected suffix", http.MethodGet, pathAPIInboxes + "/12345678901234567890123456789012/extra",
			s.domain, "", http.StatusNotFound,
		},
		{"unrelated domain", http.MethodGet, pathAPIInboxes, "unrelated.example.com", "", http.StatusNotFound},
		{"foreign origin", http.MethodPost, pathAPIInboxes, s.domain, "https://other.example.com", http.StatusForbidden},
		{"opaque origin", http.MethodPost, pathAPIInboxes, s.domain, "null", http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.path, nil)
			r.Host = tt.host
			r.Header.Set("Origin", tt.origin)
			r.SetBasicAuth(testUsername, testPassword)

			w := httptest.NewRecorder()
			s.mainHandler().ServeHTTP(w, r)
			require.Equal(t, tt.status, w.Code)
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		})
	}
}

func inboxAPIRequest(s *svc, method, path, username string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Host = s.domain

	if username != "" {
		r.SetBasicAuth(username, testPassword)
	}

	w := httptest.NewRecorder()
	s.mainHandler().ServeHTTP(w, r)

	return w
}
