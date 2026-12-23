package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAuthenticate_FollowsLiveUser(t *testing.T) {
	ctx := context.Background()
	ts := NewTokenService("test-secret-32bytes-long!!", time.Hour)
	s := openTestStore(t)
	if _, err := s.Create(ctx, "root", "pass", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	user, err := s.Create(ctx, "alice", "pass", RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := ts.IssueFor(user)
	if err != nil {
		t.Fatal(err)
	}

	if c, err := ts.Authenticate(ctx, s, tok); err != nil || c.Role != RoleAdmin {
		t.Fatalf("fresh session: claims = %+v, err = %v", c, err)
	}

	if err := s.UpdateRole(ctx, user.ID, RoleViewer); err != nil {
		t.Fatal(err)
	}
	c, err := ts.Authenticate(ctx, s, tok)
	if err != nil || c.Role != RoleViewer {
		t.Fatalf("after demotion: claims = %+v, err = %v; want role viewer", c, err)
	}
	renewed, err := ts.Reissue(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Authenticate(ctx, s, renewed); err != nil {
		t.Fatalf("reissued token rejected: %v", err)
	}

	// The same password again still counts as a change.
	if err := s.UpdatePassword(ctx, user.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	for name, old := range map[string]string{"original": tok, "reissued": renewed} {
		if _, err := ts.Authenticate(ctx, s, old); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("%s token after password change: err = %v; want ErrTokenInvalid", name, err)
		}
	}

	fresh, _ := s.GetByID(ctx, user.ID)
	tok, _ = ts.IssueFor(fresh)
	if err := s.Delete(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Authenticate(ctx, s, tok); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("deleted user: err = %v; want ErrTokenInvalid", err)
	}
}

func TestAuthenticate_RejectsTokenWithoutStamp(t *testing.T) {
	ts := NewTokenService("test-secret-32bytes-long!!", time.Hour)
	s := openTestStore(t)
	user, _ := s.Create(context.Background(), "alice", "pass", RoleAdmin)
	tok, _ := ts.Issue(user.ID, user.Username, user.Role)
	if _, err := ts.Authenticate(context.Background(), s, tok); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("err = %v; want ErrTokenInvalid", err)
	}
}

// A database fault must not look like a finished session: the UI signs the user
// out on 401.
func TestMiddleware_StoreFaultIs500(t *testing.T) {
	ts := NewTokenService("test-secret-32bytes-long!!", time.Hour)
	s := openTestStore(t)
	user, _ := s.Create(context.Background(), "alice", "pass", RoleAdmin)
	tok, _ := ts.IssueFor(user)
	_ = s.Close()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	Middleware(ts, s)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("handler reached without a verified session")
	})).ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d; want 500", rec.Code)
	}
}

func TestMiddleware_ErrorsUseAPIEnvelope(t *testing.T) {
	ts := NewTokenService("test-secret-32bytes-long!!", time.Hour)
	tok, _ := ts.Issue(1, "vera", RoleViewer)
	h := Middleware(ts, nil)(RequireRole(RoleAdmin)(http.NotFoundHandler()))
	for bearer, want := range map[string]string{
		"":    `{"error":{"code":"unauthorized","message":"missing authorization token"}}`,
		"bad": `{"error":{"code":"unauthorized","message":"invalid or expired session"}}`,
		tok:   `{"error":{"code":"forbidden","message":"your role does not allow this action"}}`,
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Errorf("body = %s; want %s", got, want)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q", ct)
		}
	}
}

func TestUserStore_KeepsLastAdmin(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	admin, _ := s.Create(ctx, "admin", "pass", RoleAdmin)
	viewer, _ := s.Create(ctx, "vera", "pass", RoleViewer)

	if err := s.UpdateRole(ctx, admin.ID, RoleOperator); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("demote last admin: err = %v; want ErrLastAdmin", err)
	}
	if err := s.Delete(ctx, admin.ID); !errors.Is(err, ErrLastAdmin) {
		t.Errorf("delete last admin: err = %v; want ErrLastAdmin", err)
	}
	if err := s.UpdateRole(ctx, admin.ID, RoleAdmin); err != nil {
		t.Errorf("admin to admin: %v", err)
	}
	if err := s.UpdateRole(ctx, 999, RoleViewer); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("unknown user: err = %v; want ErrUserNotFound", err)
	}
	if err := s.UpdateRole(ctx, viewer.ID, RoleAdmin); err != nil {
		t.Fatalf("promote: %v", err)
	}
	if err := s.UpdateRole(ctx, admin.ID, RoleViewer); err != nil {
		t.Errorf("demote with another admin left: %v", err)
	}
}

func TestUserStore_ConcurrentDemotionsKeepOneAdmin(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	var ids []int64
	for _, name := range []string{"a", "b", "c", "d"} {
		u, err := s.Create(ctx, name, "pass", RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, u.ID)
	}
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				_ = s.UpdateRole(ctx, id, RoleViewer)
			} else {
				_ = s.Delete(ctx, id)
			}
		}()
	}
	wg.Wait()
	if n, err := s.CountByRole(ctx, RoleAdmin); err != nil || n != 1 {
		t.Fatalf("admins left = %d, err = %v; want 1", n, err)
	}
}
