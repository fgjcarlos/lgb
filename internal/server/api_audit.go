package server

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/fgjcarlos/lgb/internal/auth"
)

type auditPagination struct {
	Limit   int  `json:"limit"`
	Offset  int  `json:"offset"`
	HasMore bool `json:"has_more"`
}

// handleListAudit serves GET /api/audit: newest first, filtered by from and to
// (RFC 3339), username and action. There is no total count, so that reading can
// stop at the end of the page.
func (s *Server) handleListAudit(w http.ResponseWriter, r *http.Request) {
	if s.auditLog == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "unavailable", "audit log not configured")
		return
	}
	limit, offset, ok := parsePagination(w, r)
	if !ok {
		return
	}
	params := r.URL.Query()
	query := auth.AuditQuery{Username: params.Get("username"), Action: params.Get("action"), Limit: limit, Offset: offset}
	for name, dst := range map[string]*time.Time{"from": &query.From, "to": &query.To} {
		raw := params.Get(name)
		if raw == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "bad_request", name+" must be an RFC3339 timestamp")
			return
		}
		*dst = t
	}
	events, hasMore, err := s.auditLog.Query(r.Context(), query)
	if err != nil {
		s.log.Error("audit query failed", slog.Any("error", err))
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "audit query failed")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Data       []auth.AuditEvent `json:"data"`
		Pagination auditPagination   `json:"pagination"`
	}{Data: events, Pagination: auditPagination{Limit: limit, Offset: offset, HasMore: hasMore}})
}
