package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/plc"
)

type tagSnapshotProvider interface {
	CurrentSnapshot() map[string]map[string]plc.TagValue
}

type tagResponse struct {
	PLC       string    `json:"plc"`
	Tag       string    `json:"tag"`
	Value     any       `json:"value"`
	Quality   string    `json:"quality"`
	Timestamp time.Time `json:"timestamp"`
}

type paginationResponse struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
	Count  int `json:"count"`
}

type apiErrorResponse struct {
	Error apiError `json:"error"`
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// withMiddleware wraps h with the provided middleware functions. Middleware is
// applied left-to-right, so the first element in mws is the outermost wrapper
// and therefore runs first when a request arrives.
//
//	withMiddleware(h, mw1, mw2)  →  mw1(mw2(h))
func withMiddleware(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	// Apply in reverse so that mws[0] ends up as the outermost layer.
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

func (s *Server) registerAPIRoutes(mux *http.ServeMux) {
	if s.authTokens != nil {
		mux.Handle("GET /api/tags/current",
			withMiddleware(http.HandlerFunc(s.handleCurrentTags), s.authMiddleware()))
	} else {
		mux.HandleFunc("GET /api/tags/current", s.handleCurrentTags)
	}
	mux.HandleFunc("GET /api/ws/tags", s.handleTagsWebSocket)

	// Auth endpoints — login is public; refresh, logout and me require a valid token.
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	if s.authTokens != nil {
		mux.Handle("POST /api/auth/refresh",
			withMiddleware(http.HandlerFunc(s.handleRefresh), s.authMiddleware()))
		mux.Handle("POST /api/auth/logout",
			withMiddleware(http.HandlerFunc(s.handleLogout), s.authMiddleware()))
		mux.Handle("GET /api/auth/me",
			withMiddleware(http.HandlerFunc(s.handleMe), s.authMiddleware()))
	} else {
		mux.HandleFunc("POST /api/auth/refresh", s.handleRefresh)
		mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
		mux.HandleFunc("GET /api/auth/me", s.handleMe)
	}

	// Historian query endpoint — viewer+.
	// Auth is applied whenever authTokens != nil, regardless of histStore
	// nil-ness. The handler itself guards nil histStore and returns 503.
	// This mirrors the doctor/mappings pattern (R75-4).
	if s.authTokens != nil {
		mux.Handle("GET /api/historian/query",
			withMiddleware(http.HandlerFunc(s.handleHistorianQuery), s.authMiddleware()))
		// Effective per-tag retention (#85) — viewer+, like the query.
		mux.Handle("GET /api/historian/retention",
			withMiddleware(http.HandlerFunc(s.handleHistorianRetention), s.authMiddleware()))
	} else {
		mux.HandleFunc("GET /api/historian/query", s.handleHistorianQuery)
		mux.HandleFunc("GET /api/historian/retention", s.handleHistorianRetention)
	}

	// Doctor endpoint — viewer+.
	if s.authTokens != nil {
		mux.Handle("GET /api/doctor",
			withMiddleware(http.HandlerFunc(s.handleDoctor), s.authMiddleware()))
	} else {
		mux.HandleFunc("GET /api/doctor", s.handleDoctor)
	}

	// Config / tag-mapping read endpoint — viewer+.
	if s.authTokens != nil {
		mux.Handle("GET /api/config/mappings",
			withMiddleware(http.HandlerFunc(s.handleConfigMappings), s.authMiddleware()))
	} else {
		mux.HandleFunc("GET /api/config/mappings", s.handleConfigMappings)
	}

	// Backup endpoints — admin only.
	if s.bkpMgr != nil {
		if s.authTokens != nil {
			adminMWs := []func(http.Handler) http.Handler{
				s.authMiddleware(),
				auth.RequireRole(auth.RoleAdmin),
			}
			mux.Handle("POST /api/backup/trigger",
				withMiddleware(http.HandlerFunc(s.handleBackupTrigger), adminMWs...))
			mux.Handle("GET /api/backup/status",
				withMiddleware(http.HandlerFunc(s.handleBackupStatus), adminMWs...))
			mux.Handle("GET /api/backup/snapshots",
				withMiddleware(http.HandlerFunc(s.handleBackupSnapshots), adminMWs...))
			mux.Handle("POST /api/backup/restore",
				withMiddleware(http.HandlerFunc(s.handleBackupRestore), adminMWs...))
		} else {
			mux.HandleFunc("POST /api/backup/trigger", s.handleBackupTrigger)
			mux.HandleFunc("GET /api/backup/status", s.handleBackupStatus)
			mux.HandleFunc("GET /api/backup/snapshots", s.handleBackupSnapshots)
			mux.HandleFunc("POST /api/backup/restore", s.handleBackupRestore)
		}
	}

	// User CRUD endpoints — admin only.
	if s.userStore != nil && s.authTokens != nil {
		adminMWs := []func(http.Handler) http.Handler{
			s.authMiddleware(),
			auth.RequireRole(auth.RoleAdmin),
		}
		mux.Handle("GET /api/users",
			withMiddleware(http.HandlerFunc(s.handleListUsers), adminMWs...))
		mux.Handle("POST /api/users",
			withMiddleware(http.HandlerFunc(s.handleCreateUser), adminMWs...))
		mux.Handle("GET /api/users/{id}",
			withMiddleware(http.HandlerFunc(s.handleGetUser), adminMWs...))
		mux.Handle("PUT /api/users/{id}/role",
			withMiddleware(http.HandlerFunc(s.handleUpdateUserRole), adminMWs...))
		mux.Handle("PUT /api/users/{id}/password",
			withMiddleware(http.HandlerFunc(s.handleUpdateUserPassword), adminMWs...))
		mux.Handle("DELETE /api/users/{id}",
			withMiddleware(http.HandlerFunc(s.handleDeleteUser), adminMWs...))
		mux.Handle("POST /api/auth/unlock",
			withMiddleware(http.HandlerFunc(s.handleUnlockLogin), adminMWs...))
	}

	// Tag write endpoint — requires both plcStore and writeGuard wired.
	// Any authenticated role may attempt a write; the Guard (ACL + master switch)
	// decides the outcome. (TWA-HTTP-3.1)
	s.registerWriteRoutes(mux)

	// ACL admin CRUD endpoints — admin only; registered only when aclStore is set.
	// (TWA-API-5.1)
	s.registerACLRoutes(mux)

	// Per-PLC operational status — manager-backed, viewer+.
	s.registerPLCStatusRoute(mux)

	// PLC CRUD endpoints — store-backed. Reads are viewer+ (consistent with
	// GET /api/config/mappings, which exposes the same PLC/tag data); mutations
	// are admin only.
	if s.plcStore != nil && s.authTokens != nil {
		// RequireRole is an exact-match allowlist (not a minimum rank), so
		// "viewer or higher" must enumerate every role.
		viewerMWs := []func(http.Handler) http.Handler{
			s.authMiddleware(),
			auth.RequireRole(auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin),
		}
		adminMWs := []func(http.Handler) http.Handler{
			s.authMiddleware(),
			auth.RequireRole(auth.RoleAdmin),
		}
		mux.Handle("GET /api/plcs",
			withMiddleware(http.HandlerFunc(s.handleListPLCs), viewerMWs...))
		mux.Handle("GET /api/plcs/{name}",
			withMiddleware(http.HandlerFunc(s.handleGetPLC), viewerMWs...))
		mux.Handle("POST /api/plcs",
			withMiddleware(http.HandlerFunc(s.handleCreatePLC), adminMWs...))
		mux.Handle("PUT /api/plcs/{name}",
			withMiddleware(http.HandlerFunc(s.handleUpdatePLC), adminMWs...))
		mux.Handle("DELETE /api/plcs/{name}",
			withMiddleware(http.HandlerFunc(s.handleDeletePLC), adminMWs...))
	}
}

// authMiddleware requires a live session for one of the configured users.
func (s *Server) authMiddleware() func(http.Handler) http.Handler {
	return auth.Middleware(s.authTokens, s.userStore)
}

// tagStreamBuffer is how many updates may wait for a realtime client. A scan
// delivers all the tags of a PLC at once, so it must hold several scans.
const tagStreamBuffer = 1024

// jsonValue returns v, or nil for the NaN and infinite REALs a PLC can hold:
// JSON has no such numbers and one would invalidate the whole message.
func jsonValue(v any) any {
	var f float64
	switch n := v.(type) {
	case float32:
		f = float64(n)
	case float64:
		f = n
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return v
}

// PublishTagUpdate pushes a PLC tag update to realtime API subscribers.
func (s *Server) PublishTagUpdate(update plc.TagUpdate) {
	if s.tagHub != nil {
		s.tagHub.publish(update)
	}
}

func (s *Server) handleCurrentTags(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := parsePagination(w, r)
	if !ok {
		return
	}
	provider, ok := s.plcMgr.(tagSnapshotProvider)
	if !ok || provider == nil {
		writeJSON(w, http.StatusOK, struct {
			Data       []tagResponse      `json:"data"`
			Pagination paginationResponse `json:"pagination"`
		}{Data: []tagResponse{}, Pagination: paginationResponse{Limit: limit, Offset: offset, Count: 0}})
		return
	}

	rows := flattenSnapshot(provider.CurrentSnapshot())
	count := len(rows)
	start := offset
	if start > count {
		start = count
	}
	end := start + limit
	if end > count {
		end = count
	}
	writeJSON(w, http.StatusOK, struct {
		Data       []tagResponse      `json:"data"`
		Pagination paginationResponse `json:"pagination"`
	}{Data: rows[start:end], Pagination: paginationResponse{Limit: limit, Offset: offset, Count: count}})
}

// wsAuthFrame is the first message the client must send after a WS upgrade
// when authentication is enabled. The server reads it with a 5-second deadline;
// on success it replies with {"type":"auth_ok"} before registering the
// subscriber. Invalid/missing/timeout → close 4001.
type wsAuthFrame struct {
	Type  string `json:"type"`
	Token string `json:"token"`
}

func (s *Server) handleTagsWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: s.cfg.Server.AllowedOrigins,
	})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")

	// When authentication is enabled, the client must send an auth frame as the
	// very first message before any tag data is streamed. (R71-3)
	var token string
	if s.authTokens != nil {
		authCtx, authCancel := context.WithTimeout(r.Context(), 5*time.Second)
		var frame wsAuthFrame
		readErr := wsjson.Read(authCtx, conn, &frame)
		authCancel()
		if readErr != nil || frame.Type != "auth" || frame.Token == "" {
			_ = conn.Close(websocket.StatusCode(4001), "auth failed")
			return
		}
		token = frame.Token
		if _, err := s.authTokens.Authenticate(r.Context(), s.userStore, token); err != nil {
			_ = conn.Close(websocket.StatusCode(4001), "auth failed")
			return
		}
		if err := wsjson.Write(r.Context(), conn, struct {
			Type string `json:"type"`
		}{Type: "auth_ok"}); err != nil {
			return
		}
	}

	sub := newTagSubscriber(tagStreamBuffer, s.cfg.ChangeOnValue.Realtime, config.HeartbeatInterval(s.cfg.ChangeOnValue.RealtimeHeartbeat))
	sub.setFilter(r.URL.Query().Get("plc"), r.URL.Query().Get("tag"))
	s.tagHub.register(sub)
	defer s.tagHub.unregister(sub)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	writeErr := make(chan error, 1)
	var writeMu sync.Mutex
	writeJSONMessage := func(value any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return wsjson.Write(ctx, conn, value)
	}

	// endSession closes the stream once its session is over: user deleted,
	// password changed or token expired. A store fault keeps the stream; the
	// next ping checks again.
	endSession := func() bool {
		if s.authTokens == nil {
			return false
		}
		_, err := s.authTokens.Authenticate(ctx, s.userStore, token)
		if !errors.Is(err, auth.ErrTokenInvalid) && !errors.Is(err, auth.ErrTokenExpired) {
			return false
		}
		_ = conn.Close(websocket.StatusCode(4001), "session ended")
		cancel()
		return true
	}

	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case update, ok := <-sub.ch:
				if !ok {
					return
				}
				msg := struct {
					Type      string    `json:"type"`
					PLC       string    `json:"plc"`
					Tag       string    `json:"tag"`
					Value     any       `json:"value"`
					Quality   string    `json:"quality"`
					Timestamp time.Time `json:"timestamp"`
				}{Type: "tag_update", PLC: update.PLCName, Tag: update.Tag, Value: jsonValue(update.Value), Quality: update.Quality, Timestamp: update.Timestamp}
				if err := writeJSONMessage(msg); err != nil {
					cancel()
					writeErr <- err
					return
				}
			case <-sub.recheck:
				if endSession() {
					return
				}
			case <-ticker.C:
				if endSession() {
					return
				}
				if err := writeJSONMessage(struct {
					Type string `json:"type"`
				}{Type: "ping"}); err != nil {
					cancel()
					writeErr <- err
					return
				}
			}
		}
	}()

	if err := writeJSONMessage(struct {
		Type string `json:"type"`
		PLC  string `json:"plc,omitempty"`
		Tag  string `json:"tag,omitempty"`
	}{Type: "subscribed", PLC: r.URL.Query().Get("plc"), Tag: r.URL.Query().Get("tag")}); err != nil {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-writeErr:
			return
		default:
		}

		var msg tagWSClientMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			return
		}
		switch msg.Type {
		case "subscribe":
			sub.setFilter(msg.PLC, msg.Tag)
			if err := writeJSONMessage(struct {
				Type string `json:"type"`
				PLC  string `json:"plc,omitempty"`
				Tag  string `json:"tag,omitempty"`
			}{Type: "subscribed", PLC: msg.PLC, Tag: msg.Tag}); err != nil {
				return
			}
		case "unsubscribe":
			sub.unsubscribe()
			if err := writeJSONMessage(struct {
				Type string `json:"type"`
			}{Type: "unsubscribed"}); err != nil {
				return
			}
		case "ping":
			if err := writeJSONMessage(struct {
				Type string `json:"type"`
			}{Type: "pong"}); err != nil {
				return
			}
		default:
			if err := writeJSONMessage(struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			}{Type: "error", Code: "bad_message", Message: "type must be subscribe, unsubscribe, or ping"}); err != nil {
				return
			}
		}
	}
}

type tagWSClientMessage struct {
	Type string `json:"type"`
	PLC  string `json:"plc,omitempty"`
	Tag  string `json:"tag,omitempty"`
}

func parsePagination(w http.ResponseWriter, r *http.Request) (limit int, offset int, ok bool) {
	limit = 100
	offset = 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 1000 {
			writeAPIError(w, http.StatusBadRequest, "bad_request", "limit must be an integer between 1 and 1000")
			return 0, 0, false
		}
		limit = parsed
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeAPIError(w, http.StatusBadRequest, "bad_request", "offset must be a non-negative integer")
			return 0, 0, false
		}
		offset = parsed
	}
	return limit, offset, true
}

func flattenSnapshot(snapshot map[string]map[string]plc.TagValue) []tagResponse {
	rows := make([]tagResponse, 0)
	for plcName, tags := range snapshot {
		for tagName, value := range tags {
			rows = append(rows, tagResponse{PLC: plcName, Tag: tagName, Value: jsonValue(value.Value), Quality: value.Quality, Timestamp: value.Timestamp})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].PLC == rows[j].PLC {
			return rows[i].Tag < rows[j].Tag
		}
		return rows[i].PLC < rows[j].PLC
	})
	return rows
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, apiErrorResponse{Error: apiError{Code: code, Message: message}})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		_, _ = fmt.Fprintf(w, `{"error":{"code":"internal_error","message":%q}}`, err.Error())
	}
}
