package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/auth"
)

func TestAuditAPI_ListFiltersNewestFirst(t *testing.T) {
	env := newUsersAuditEnv(t)
	admin := env.seedUser(t, "root", auth.RoleAdmin)
	tok := sessionToken(t, env.tokens, admin)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, u := range []string{"alice", "bob", "alice", "alice"} {
		if err := env.auditLog.Log(auth.AuditEvent{Timestamp: base.Add(time.Duration(i) * time.Hour), Action: "login", Username: u}); err != nil {
			t.Fatal(err)
		}
	}

	resp := doRequest(t, http.MethodGet, env.baseURL+
		"/api/audit?username=alice&action=login&from=2026-01-01T01:00:00Z&to=2026-01-01T04:00:00%2B01:00&limit=1&offset=0", "", tok)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var body struct {
		Data       []auth.AuditEvent `json:"data"`
		Pagination map[string]any    `json:"pagination"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Data) != 1 || !body.Data[0].Timestamp.Equal(base.Add(3*time.Hour)) {
		t.Errorf("data = %+v; want the 03:00 event", body.Data)
	}
	if body.Pagination["limit"] != 1.0 || body.Pagination["offset"] != 0.0 || body.Pagination["has_more"] != true || len(body.Pagination) != 3 {
		t.Errorf("pagination = %v", body.Pagination)
	}

	empty := doRequest(t, http.MethodGet, env.baseURL+"/api/audit?username=nobody", "", tok)
	defer empty.Body.Close()
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(empty.Body).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["data"]) != "[]" {
		t.Errorf("data = %s; want []", raw["data"])
	}
}

func TestAuditAPI_Rejections(t *testing.T) {
	env := newUsersAuditEnv(t)
	admin := env.seedUser(t, "root", auth.RoleAdmin)
	tokens := map[string]string{"admin": sessionToken(t, env.tokens, admin)}
	for _, role := range []auth.Role{auth.RoleViewer, auth.RoleOperator} {
		tokens[string(role)] = sessionToken(t, env.tokens, env.seedUser(t, string(role), role))
	}
	for _, tc := range []struct {
		as, query string
		want      int
	}{
		{"viewer", "", http.StatusForbidden},
		{"operator", "", http.StatusForbidden},
		{"", "", http.StatusUnauthorized},
		{"admin", "?from=yesterday", http.StatusBadRequest},
		{"admin", "?to=2026-01-01", http.StatusBadRequest},
		{"admin", "?limit=0", http.StatusBadRequest},
		{"admin", "?offset=-1", http.StatusBadRequest},
	} {
		resp := doRequest(t, http.MethodGet, env.baseURL+"/api/audit"+tc.query, "", tokens[tc.as])
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%q %q: status = %d; want %d", tc.as, tc.query, resp.StatusCode, tc.want)
		}
	}
}

func TestAuditAPI_NoAuditLogUnavailable(t *testing.T) {
	store, err := auth.OpenUserStore(t.Context(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tokens := auth.NewTokenService("test-secret-32bytes-long!!", time.Hour)
	_, baseURL, stopSrv := startAPITestServerWithOpts(t, &snapshotPLCManager{}, Opts{AuthTokens: tokens, UserStore: store})
	defer stopSrv()
	admin, err := store.Create(t.Context(), "auditor", "password1234", auth.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	resp := doRequest(t, http.MethodGet, baseURL+"/api/audit", "", sessionToken(t, tokens, admin))
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d; want 503", resp.StatusCode)
	}
}
