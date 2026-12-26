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

// viewerUp lists every role: RequireRole is an exact-match allowlist, not a
// minimum rank.
var viewerUp = []auth.Role{auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin}

// handle registers a route that needs a live session and, when roles are given,
// one of them. Without authentication (tests only) the route is open.
func (s *Server) handle(mux *http.ServeMux, pattern string, h http.HandlerFunc, roles ...auth.Role) {
	if s.authTokens == nil {
		mux.HandleFunc(pattern, h)
		return
	}
	mws := []func(http.Handler) http.Handler{s.authMiddleware()}
	if len(roles) > 0 {
		mws = append(mws, auth.RequireRole(roles...))
	}
	mux.Handle(pattern, withMiddleware(h, mws...))
}

func (s *Server) registerAPIRoutes(mux *http.ServeMux) {
	// Public: login, and the WebSocket, which authenticates with its first frame.
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("GET /api/ws/tags", s.handleTagsWebSocket)

	// Any session. Handlers answer 503 when the component they read is not wired.
	s.handle(mux, "POST /api/auth/refresh", s.handleRefresh)
	mux.Handle("POST /api/auth/logout", s.logoutRoute())
	s.handle(mux, "GET /api/auth/me", s.handleMe)
	s.handle(mux, "GET /api/tags/current", s.handleCurrentTags)
	s.handle(mux, "GET /api/historian/query", s.handleHistorianQuery)
	s.handle(mux, "GET /api/historian/retention", s.handleHistorianRetention)
	s.handle(mux, "GET /api/doctor", s.handleDoctor)
	s.handle(mux, "GET /api/config/mappings", s.handleConfigMappings)

	if s.bkpMgr != nil {
		s.handle(mux, "POST /api/backup/trigger", s.handleBackupTrigger, auth.RoleAdmin)
		s.handle(mux, "GET /api/backup/status", s.handleBackupStatus, auth.RoleAdmin)
		s.handle(mux, "GET /api/backup/snapshots", s.handleBackupSnapshots, auth.RoleAdmin)
		s.handle(mux, "POST /api/backup/restore", s.handleBackupRestore, auth.RoleAdmin)
	}

	// The audit trail and user and PLC management are never open, not even
	// without authentication.
	if s.authTokens != nil {
		s.handle(mux, "GET /api/audit", s.handleListAudit, auth.RoleAdmin)
	}
	if s.userStore != nil && s.authTokens != nil {
		s.handle(mux, "GET /api/users", s.handleListUsers, auth.RoleAdmin)
		s.handle(mux, "POST /api/users", s.handleCreateUser, auth.RoleAdmin)
		s.handle(mux, "GET /api/users/{id}", s.handleGetUser, auth.RoleAdmin)
		s.handle(mux, "PUT /api/users/{id}/role", s.handleUpdateUserRole, auth.RoleAdmin)
		s.handle(mux, "PUT /api/users/{id}/password", s.handleUpdateUserPassword, auth.RoleAdmin)
		s.handle(mux, "DELETE /api/users/{id}", s.handleDeleteUser, auth.RoleAdmin)
		s.handle(mux, "DELETE /api/users/{id}/sessions", s.handleEndUserSessions, auth.RoleAdmin)
		s.handle(mux, "POST /api/auth/unlock", s.handleUnlockLogin, auth.RoleAdmin)
	}
	if s.plcStore != nil && s.authTokens != nil {
		s.handle(mux, "GET /api/plcs", s.handleListPLCs, viewerUp...)
		s.handle(mux, "GET /api/plcs/{name}", s.handleGetPLC, viewerUp...)
		s.handle(mux, "POST /api/plcs", s.handleCreatePLC, auth.RoleAdmin)
		s.handle(mux, "PUT /api/plcs/{name}", s.handleUpdatePLC, auth.RoleAdmin)
		s.handle(mux, "DELETE /api/plcs/{name}", s.handleDeletePLC, auth.RoleAdmin)
		// {name} does not match an empty name, which old versions could store (#195).
		s.handle(mux, "PUT /api/plcs/{$}", s.handleUpdatePLC, auth.RoleAdmin)
		s.handle(mux, "DELETE /api/plcs/{$}", s.handleDeletePLC, auth.RoleAdmin)
	}

	s.registerWriteRoutes(mux)
	s.registerACLRoutes(mux)
	s.registerPLCStatusRoute(mux)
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
	// password changed, signed out, sessions ended or token expired. A store
	// fault keeps the stream; the next ping checks again.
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
