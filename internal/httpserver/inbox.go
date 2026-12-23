package httpserver

import (
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/pilat/tripflare/internal/store"
)

type inboxResponse struct {
	store.Inbox
	Address string `json:"address"`
}

type inboxDetailResponse struct {
	inboxResponse
	Messages []store.MailMessage `json:"messages"`
}

func (s *svc) handleInboxAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	host, _, _ := strings.Cut(r.Host, ":")
	if !strings.EqualFold(host, s.domain) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	r, ok := s.requireAuth(w, r)
	if !ok {
		return
	}

	if s.inboxTTL <= 0 {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	if r.URL.Path == pathAPIInboxes {
		s.routeInboxCollection(w, r)
		return
	}

	id := strings.TrimPrefix(r.URL.Path, pathAPIInboxes+"/")
	if !validInboxID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	s.routeInboxResource(w, r, id)
}

func (s *svc) routeInboxCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleListInboxes(w, r)
	case http.MethodPost:
		if allowInboxMutation(w, r) {
			s.handleCreateInbox(w, r)
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *svc) routeInboxResource(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case http.MethodGet:
		s.handleGetInbox(w, r, id)
	case http.MethodDelete:
		if allowInboxMutation(w, r) {
			s.handleDeleteInbox(w, r, id)
		}
	default:
		w.Header().Set("Allow", "GET, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func allowInboxMutation(w http.ResponseWriter, r *http.Request) bool {
	// Browsers attach Basic Auth credentials to requests such as cross-site form posts.
	scheme := "http://"
	if r.TLS != nil {
		scheme = "https://"
	}

	origin := r.Header.Get("Origin")
	if origin != "" && !strings.EqualFold(origin, scheme+r.Host) {
		writeError(w, http.StatusForbidden, "cross-origin request")
		return false
	}

	return true
}

func validInboxID(id string) bool {
	if len(id) != 32 || id != strings.ToLower(id) {
		return false
	}

	_, err := hex.DecodeString(id)

	return err == nil
}

func (s *svc) makeInboxResponse(inbox store.Inbox) inboxResponse {
	return inboxResponse{Inbox: inbox, Address: inbox.ID + "@" + s.domain}
}

func (s *svc) handleListInboxes(w http.ResponseWriter, r *http.Request) {
	inboxes, err := s.store.ListInboxes(r.Context(), usernameFromContext(r.Context()))
	if err != nil {
		slog.Error("failed to list inboxes", "error", err)
		writeError(w, http.StatusServiceUnavailable, "service unavailable")

		return
	}

	items := make([]inboxResponse, 0, len(inboxes))
	for _, inbox := range inboxes {
		items = append(items, s.makeInboxResponse(inbox))
	}

	writeJSON(w, http.StatusOK, items)
}

func (s *svc) handleCreateInbox(w http.ResponseWriter, r *http.Request) {
	inbox, err := s.store.CreateInbox(r.Context(), usernameFromContext(r.Context()), s.inboxTTL)
	if errors.Is(err, store.ErrInboxFull) {
		writeError(w, http.StatusConflict, "inbox limit reached")
		return
	}

	if err != nil {
		slog.Error("failed to create inbox", "error", err)
		writeError(w, http.StatusServiceUnavailable, "service unavailable")

		return
	}

	writeJSON(w, http.StatusCreated, s.makeInboxResponse(inbox))
}

func (s *svc) handleGetInbox(w http.ResponseWriter, r *http.Request, id string) {
	owner := usernameFromContext(r.Context())

	inboxes, err := s.store.ListInboxes(r.Context(), owner)
	if err != nil {
		slog.Error("failed to load inbox metadata", "error", err)
		writeError(w, http.StatusServiceUnavailable, "service unavailable")

		return
	}

	index := slices.IndexFunc(inboxes, func(inbox store.Inbox) bool { return inbox.ID == id })
	if index == -1 {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	messages, err := s.store.ListMail(r.Context(), owner, id)
	if errors.Is(err, store.ErrInboxNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	if err != nil {
		slog.Error("failed to list messages", "error", err)
		writeError(w, http.StatusServiceUnavailable, "service unavailable")

		return
	}

	writeJSON(w, http.StatusOK, inboxDetailResponse{
		inboxResponse: s.makeInboxResponse(inboxes[index]),
		Messages:      messages,
	})
}

func (s *svc) handleDeleteInbox(w http.ResponseWriter, r *http.Request, id string) {
	err := s.store.DeleteInbox(r.Context(), usernameFromContext(r.Context()), id)
	if errors.Is(err, store.ErrInboxNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	if err != nil {
		slog.Error("failed to delete inbox", "error", err)
		writeError(w, http.StatusServiceUnavailable, "service unavailable")

		return
	}

	w.WriteHeader(http.StatusNoContent)
}
