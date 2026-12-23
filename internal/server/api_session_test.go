package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/fgjcarlos/lgb/internal/auth"
)

func statusOf(t *testing.T, method, url, body, tok string) int {
	t.Helper()
	resp := doRequest(t, method, url, body, tok)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestSession_EndsWithUserDeletion(t *testing.T) {
	env := newUsersAuditEnv(t)
	root := sessionToken(t, env.tokens, env.seedUser(t, "root", auth.RoleAdmin))
	bob := env.seedUser(t, "bob", auth.RoleAdmin)
	bobTok := sessionToken(t, env.tokens, bob)

	if got := statusOf(t, http.MethodGet, env.baseURL+"/api/users", "", bobTok); got != http.StatusOK {
		t.Fatalf("before deletion: %d", got)
	}
	if got := statusOf(t, http.MethodDelete, fmt.Sprintf("%s/api/users/%d", env.baseURL, bob.ID), "", root); got != http.StatusNoContent {
		t.Fatalf("delete: %d", got)
	}
	for _, path := range []string{"/api/users", "/api/tags/current", "/api/auth/me"} {
		if got := statusOf(t, http.MethodGet, env.baseURL+path, "", bobTok); got != http.StatusUnauthorized {
			t.Errorf("GET %s with the deleted user's token = %d; want 401", path, got)
		}
	}
	if got := statusOf(t, http.MethodPost, env.baseURL+"/api/auth/refresh", "", bobTok); got != http.StatusUnauthorized {
		t.Errorf("refresh = %d; want 401", got)
	}
}

func TestSession_RoleChangeAppliesToNextRequest(t *testing.T) {
	env := newUsersAuditEnv(t)
	root := sessionToken(t, env.tokens, env.seedUser(t, "root", auth.RoleAdmin))
	bob := env.seedUser(t, "bob", auth.RoleAdmin)
	bobTok := sessionToken(t, env.tokens, bob)

	url := fmt.Sprintf("%s/api/users/%d/role", env.baseURL, bob.ID)
	if got := statusOf(t, http.MethodPut, url, `{"role":"viewer"}`, root); got != http.StatusOK {
		t.Fatalf("demote: %d", got)
	}
	if got := statusOf(t, http.MethodGet, env.baseURL+"/api/users", "", bobTok); got != http.StatusForbidden {
		t.Errorf("admin route after demotion = %d; want 403", got)
	}
	resp := doRequest(t, http.MethodGet, env.baseURL+"/api/auth/me", "", bobTok)
	defer resp.Body.Close()
	var me sessionUserResponse
	if err := json.NewDecoder(resp.Body).Decode(&me); err != nil || me.User.Role != "viewer" {
		t.Errorf("/me = %+v, err = %v; want role viewer", me, err)
	}
}

func TestSession_EndsWithPasswordReset(t *testing.T) {
	env := newUsersAuditEnv(t)
	root := sessionToken(t, env.tokens, env.seedUser(t, "root", auth.RoleAdmin))
	bob := env.seedUser(t, "bob", auth.RoleViewer)
	bobTok := sessionToken(t, env.tokens, bob)

	url := fmt.Sprintf("%s/api/users/%d/password", env.baseURL, bob.ID)
	if got := statusOf(t, http.MethodPut, url, `{"password":"another-password-1"}`, root); got != http.StatusNoContent {
		t.Fatalf("reset: %d", got)
	}
	if got := statusOf(t, http.MethodGet, env.baseURL+"/api/auth/me", "", bobTok); got != http.StatusUnauthorized {
		t.Errorf("old session after reset = %d; want 401", got)
	}
	if got := statusOf(t, http.MethodGet, env.baseURL+"/api/auth/me", "", root); got != http.StatusOK {
		t.Errorf("another user's session = %d; want 200", got)
	}
	if got := postLogin(t, env.baseURL, "bob", "another-password-1"); got != http.StatusOK {
		t.Errorf("login with the new password = %d", got)
	}
}

func TestUpdateUserRole_LastAdmin409(t *testing.T) {
	env := newUsersAuditEnv(t)
	admin := env.seedUser(t, "root", auth.RoleAdmin)
	tok := sessionToken(t, env.tokens, admin)

	url := fmt.Sprintf("%s/api/users/%d/role", env.baseURL, admin.ID)
	resp := doRequest(t, http.MethodPut, url, `{"role":"viewer"}`, tok)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("demote last admin = %d; want 409", resp.StatusCode)
	}
	assertHTTPErrorCode(t, resp, "last_admin")
	if got := statusOf(t, http.MethodGet, env.baseURL+"/api/users", "", tok); got != http.StatusOK {
		t.Errorf("admin locked out: %d", got)
	}
	for _, ev := range readAuditEventsDCMD(t, env.auditDir) {
		if ev.Action == "user.role_change" {
			t.Errorf("rejected change was audited as done: %+v", ev)
		}
	}
}

// openTagStream authenticates a tag stream and waits until it is subscribed.
func openTagStream(t *testing.T, ctx context.Context, baseURL, tok string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(baseURL, "http")+"/api/ws/tags", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	if err := wsjson.Write(ctx, conn, wsAuthFrame{Type: "auth", Token: tok}); err != nil {
		t.Fatalf("auth frame: %v", err)
	}
	for _, want := range []string{"auth_ok", "subscribed"} {
		var msg struct {
			Type string `json:"type"`
		}
		if err := wsjson.Read(ctx, conn, &msg); err != nil || msg.Type != want {
			t.Fatalf("got %q, err = %v; want %q", msg.Type, err, want)
		}
	}
	return conn
}

func TestTagStream_ClosesWhenSessionEnds(t *testing.T) {
	for name, change := range map[string]struct{ method, path, body string }{
		"user deleted":     {http.MethodDelete, "", ""},
		"password changed": {http.MethodPut, "/password", `{"password":"another-password-1"}`},
	} {
		t.Run(name, func(t *testing.T) {
			env := newUsersAuditEnv(t)
			root := sessionToken(t, env.tokens, env.seedUser(t, "root", auth.RoleAdmin))
			bob := env.seedUser(t, "bob", auth.RoleViewer)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			bobStream := openTagStream(t, ctx, env.baseURL, sessionToken(t, env.tokens, bob))
			rootStream := openTagStream(t, ctx, env.baseURL, root)

			url := fmt.Sprintf("%s/api/users/%d%s", env.baseURL, bob.ID, change.path)
			if got := statusOf(t, change.method, url, change.body, root); got != http.StatusNoContent {
				t.Fatalf("%s: %d", name, got)
			}
			_, _, err := bobStream.Read(ctx)
			if websocket.CloseStatus(err) != 4001 {
				t.Fatalf("stream of the ended session: err = %v; want close 4001", err)
			}

			// Everyone else keeps streaming.
			if err := wsjson.Write(ctx, rootStream, map[string]string{"type": "ping"}); err != nil {
				t.Fatal(err)
			}
			var msg map[string]any
			if err := wsjson.Read(ctx, rootStream, &msg); err != nil || msg["type"] != "pong" {
				t.Fatalf("other stream: msg = %v, err = %v", msg, err)
			}
		})
	}
}

func TestTagStream_ClosesWhenTokenExpires(t *testing.T) {
	tokens := auth.NewTokenService("test-secret-32bytes-long!!", 2*time.Second)
	srv, baseURL, stop := startAPITestServerWithOpts(t, &snapshotPLCManager{}, Opts{AuthTokens: tokens})
	defer stop()
	tok, _ := tokens.Issue(1, "vera", auth.RoleViewer)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn := openTagStream(t, ctx, baseURL, tok)

	time.Sleep(2100 * time.Millisecond)
	srv.tagHub.recheckSessions() // stands in for the 30 s ping
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != 4001 {
		t.Fatalf("err = %v; want close 4001", err)
	}
}
