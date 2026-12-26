package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/golang-jwt/jwt/v5"

	"github.com/fgjcarlos/lgb/internal/auth"
)

// bearerAndCookie returns the status of GET /api/auth/me over each transport.
func bearerAndCookie(t *testing.T, baseURL, tok string) (int, int) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/auth/me", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return statusOf(t, http.MethodGet, baseURL+"/api/auth/me", "", tok), resp.StatusCode
}

func wantSession(t *testing.T, baseURL, name, tok string, want int) {
	t.Helper()
	if bearer, cookie := bearerAndCookie(t, baseURL, tok); bearer != want || cookie != want {
		t.Errorf("%s: bearer = %d, cookie = %d; want %d", name, bearer, cookie, want)
	}
}

func refreshToken(t *testing.T, baseURL, tok string) string {
	t.Helper()
	resp := doRequest(t, http.MethodPost, baseURL+"/api/auth/refresh", "", tok)
	defer resp.Body.Close()
	var body tokenResponse
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("refresh = %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body.Token
}

func signOut(t *testing.T, baseURL, tok string) {
	t.Helper()
	if got := statusOf(t, http.MethodPost, baseURL+"/api/auth/logout", "", tok); got != http.StatusNoContent {
		t.Fatalf("logout = %d; want 204", got)
	}
}

func TestLogout_RevokesTheWholeSessionOnly(t *testing.T) {
	for _, signOutWith := range []string{"first", "refreshed"} {
		t.Run(signOutWith+" token", func(t *testing.T) {
			env := newUsersAuditEnv(t)
			bob := env.seedUser(t, "bob", auth.RoleViewer)
			first := sessionToken(t, env.tokens, bob)
			other := sessionToken(t, env.tokens, bob)
			time.Sleep(1100 * time.Millisecond) // a new iat, so the refreshed token differs
			refreshed := refreshToken(t, env.baseURL, first)
			if first == refreshed || first == other {
				t.Fatal("tokens must differ")
			}

			tok := map[string]string{"first": first, "refreshed": refreshed}[signOutWith]
			signOut(t, env.baseURL, tok)

			wantSession(t, env.baseURL, "first", first, http.StatusUnauthorized)
			wantSession(t, env.baseURL, "refreshed", refreshed, http.StatusUnauthorized)
			wantSession(t, env.baseURL, "other session", other, http.StatusOK)
			if got := statusOf(t, http.MethodPost, env.baseURL+"/api/auth/refresh", "", first); got != http.StatusUnauthorized {
				t.Errorf("refresh after logout = %d; want 401", got)
			}
		})
	}
}

// preUpgradeToken is the token an earlier version issued: no sid, and a stamp
// over the password hash alone.
func preUpgradeToken(t *testing.T, u *auth.User) string {
	t.Helper()
	sum := sha256.Sum256([]byte("lgb-session:" + u.PasswordHash))
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"uid": u.ID, "sub": u.Username, "role": u.Role, "stp": hex.EncodeToString(sum[:16]),
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "iss": "lgb",
	}).SignedString([]byte("test-secret-32bytes-long!!"))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// reencoded changes only unused bits of the signature's last character: the
// same signature in different text.
func reencoded(tok string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	i := strings.IndexByte(alphabet, tok[len(tok)-1])
	return tok[:len(tok)-1] + string(alphabet[i^1])
}

func TestLogout_PreUpgradeToken(t *testing.T) {
	for _, signOutWith := range []string{"old", "refreshed"} {
		t.Run(signOutWith+" token", func(t *testing.T) {
			env := newUsersAuditEnv(t)
			bob := env.seedUser(t, "bob", auth.RoleViewer)
			old := preUpgradeToken(t, bob)
			wantSession(t, env.baseURL, "before logout", old, http.StatusOK)
			wantSession(t, env.baseURL, "re-encoded before logout", reencoded(old), http.StatusOK)
			refreshed := refreshToken(t, env.baseURL, old)
			claims, err := env.tokens.Validate(refreshed)
			if err != nil || claims.SessionID == "" {
				t.Fatalf("refreshed claims = %+v, err = %v; want a sid", claims, err)
			}

			signOut(t, env.baseURL, map[string]string{"old": old, "refreshed": refreshed}[signOutWith])

			wantSession(t, env.baseURL, "old", old, http.StatusUnauthorized)
			wantSession(t, env.baseURL, "re-encoded", reencoded(old), http.StatusUnauthorized)
			wantSession(t, env.baseURL, "refreshed", refreshed, http.StatusUnauthorized)
		})
	}
}

// A revocation that cannot be stored or checked is reported: the token stays
// valid and the client must know. The cookie goes either way.
func TestLogout_CannotRevokeIs500(t *testing.T) {
	for name, breakStore := range map[string]func(*testing.T, *auth.UserStore, string){
		"write fails": func(t *testing.T, _ *auth.UserStore, path string) {
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TRIGGER no_revoke BEFORE INSERT ON revoked_sessions
				BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
				t.Fatal(err)
			}
		},
		"store down": func(_ *testing.T, store *auth.UserStore, _ string) { _ = store.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "users.db")
			store, err := auth.OpenUserStore(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			tokens := auth.NewTokenService("test-secret-32bytes-long!!", time.Hour)
			_, baseURL, stop := startAPITestServerWithOpts(t, &snapshotPLCManager{},
				Opts{AuthTokens: tokens, UserStore: store})
			defer stop()
			bob, err := store.Create(ctx, "bob", "password1234", auth.RoleViewer)
			if err != nil {
				t.Fatal(err)
			}
			tok := sessionToken(t, tokens, bob)
			breakStore(t, store, path)

			resp := doRequest(t, http.MethodPost, baseURL+"/api/auth/logout", "", tok)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusInternalServerError {
				t.Fatalf("logout = %d; want 500", resp.StatusCode)
			}
			assertHTTPErrorCode(t, resp, "internal_error")
			cookie := resp.Header.Get("Set-Cookie")
			if !strings.HasPrefix(cookie, sessionCookieName+"=;") || !strings.Contains(cookie, "Max-Age=0") {
				t.Errorf("Set-Cookie = %q; want the session cookie cleared", cookie)
			}
		})
	}
}

func TestLogout_ClosesTheSessionStream(t *testing.T) {
	env := newUsersAuditEnv(t)
	bob := env.seedUser(t, "bob", auth.RoleViewer)
	tok, other := sessionToken(t, env.tokens, bob), sessionToken(t, env.tokens, bob)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream := openTagStream(t, ctx, env.baseURL, tok)
	otherStream := openTagStream(t, ctx, env.baseURL, other)

	signOut(t, env.baseURL, tok)

	if _, _, err := stream.Read(ctx); websocket.CloseStatus(err) != 4001 {
		t.Fatalf("signed-out stream: err = %v; want close 4001", err)
	}
	wantPong(t, ctx, otherStream)
}

func wantPong(t *testing.T, ctx context.Context, conn *websocket.Conn) {
	t.Helper()
	if err := wsjson.Write(ctx, conn, map[string]string{"type": "ping"}); err != nil {
		t.Fatal(err)
	}
	var msg map[string]any
	if err := wsjson.Read(ctx, conn, &msg); err != nil || msg["type"] != "pong" {
		t.Fatalf("other stream: msg = %v, err = %v", msg, err)
	}
}

func TestEndUserSessions(t *testing.T) {
	env := newUsersAuditEnv(t)
	rootUser := env.seedUser(t, "root", auth.RoleAdmin)
	root := sessionToken(t, env.tokens, rootUser)
	bob := env.seedUser(t, "bob", auth.RoleViewer)
	bob1, bob2 := sessionToken(t, env.tokens, bob), preUpgradeToken(t, bob)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bobStream := openTagStream(t, ctx, env.baseURL, bob1)
	rootStream := openTagStream(t, ctx, env.baseURL, root)

	url := fmt.Sprintf("%s/api/users/%d/sessions", env.baseURL, bob.ID)
	if got := statusOf(t, http.MethodDelete, url, "", root); got != http.StatusNoContent {
		t.Fatalf("end sessions = %d; want 204", got)
	}
	if _, _, err := bobStream.Read(ctx); websocket.CloseStatus(err) != 4001 {
		t.Fatalf("stream of the ended session: err = %v; want close 4001", err)
	}
	wantPong(t, ctx, rootStream)
	wantSession(t, env.baseURL, "bob 1", bob1, http.StatusUnauthorized)
	wantSession(t, env.baseURL, "bob 2", bob2, http.StatusUnauthorized)
	wantSession(t, env.baseURL, "another user", root, http.StatusOK)
	if got := postLogin(t, env.baseURL, "bob", "password1234"); got != http.StatusOK {
		t.Errorf("login after ending sessions = %d; want 200", got)
	}
	fresh, err := env.store.GetByID(ctx, bob.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantSession(t, env.baseURL, "new session", sessionToken(t, env.tokens, fresh), http.StatusOK)

	var events []auth.AuditEvent
	for _, ev := range readAuditEventsDCMD(t, env.auditDir) {
		if ev.Action == "user.sessions_end" {
			events = append(events, ev)
		}
	}
	if len(events) != 1 || events[0].Username != "root" || events[0].TargetID != bob.ID {
		t.Errorf("audit events = %+v; want one by root on bob", events)
	}
}

func TestEndUserSessions_Rejected(t *testing.T) {
	env := newUsersAuditEnv(t)
	root := sessionToken(t, env.tokens, env.seedUser(t, "root", auth.RoleAdmin))
	bob := env.seedUser(t, "bob", auth.RoleViewer)
	bobTok := sessionToken(t, env.tokens, bob)
	operator := sessionToken(t, env.tokens, env.seedUser(t, "olga", auth.RoleOperator))

	bobURL := fmt.Sprintf("%s/api/users/%d/sessions", env.baseURL, bob.ID)
	for name, c := range map[string]struct {
		url, tok string
		want     int
	}{
		"anonymous":    {bobURL, "", http.StatusUnauthorized},
		"viewer":       {bobURL, bobTok, http.StatusForbidden},
		"operator":     {bobURL, operator, http.StatusForbidden},
		"unknown user": {env.baseURL + "/api/users/999/sessions", root, http.StatusNotFound},
		"bad id":       {env.baseURL + "/api/users/x/sessions", root, http.StatusBadRequest},
	} {
		if got := statusOf(t, http.MethodDelete, c.url, "", c.tok); got != c.want {
			t.Errorf("%s = %d; want %d", name, got, c.want)
		}
	}
	wantSession(t, env.baseURL, "bob", bobTok, http.StatusOK)
	for _, ev := range readAuditEventsDCMD(t, env.auditDir) {
		if ev.Action == "user.sessions_end" {
			t.Errorf("rejected request was audited as done: %+v", ev)
		}
	}
}
