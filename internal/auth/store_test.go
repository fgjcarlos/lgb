package auth

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func openTestStore(t *testing.T) *UserStore {
	t.Helper()
	s, err := OpenUserStore(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("OpenUserStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestUserStore_CreateAndGetByUsername(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	user, err := s.Create(ctx, "alice", "password123", RoleAdmin)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if user.ID == 0 {
		t.Error("expected non-zero ID")
	}
	if user.Username != "alice" {
		t.Errorf("Username = %q; want alice", user.Username)
	}
	if user.Role != RoleAdmin {
		t.Errorf("Role = %q; want admin", user.Role)
	}

	got, err := s.GetByUsername(ctx, "alice")
	if err != nil {
		t.Fatalf("GetByUsername: %v", err)
	}
	if got.ID != user.ID {
		t.Errorf("ID mismatch: %d vs %d", got.ID, user.ID)
	}
}

func TestUserStore_DuplicateUsername(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	_, _ = s.Create(ctx, "alice", "pass1", RoleAdmin)
	_, err := s.Create(ctx, "alice", "pass2", RoleViewer)
	if err != ErrUserAlreadyExists {
		t.Errorf("expected ErrUserAlreadyExists, got %v", err)
	}
}

func TestUserStore_GetByID(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	user, _ := s.Create(ctx, "bob", "pass", RoleOperator)
	got, err := s.GetByID(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.Username != "bob" {
		t.Errorf("Username = %q; want bob", got.Username)
	}
}

func TestUserStore_NotFound(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	_, err := s.GetByUsername(ctx, "nobody")
	if err != ErrUserNotFound {
		t.Errorf("expected ErrUserNotFound, got %v", err)
	}

	_, err = s.GetByID(ctx, 999)
	if err != ErrUserNotFound {
		t.Errorf("expected ErrUserNotFound, got %v", err)
	}
}

func TestUserStore_List(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	_, _ = s.Create(ctx, "alice", "pass", RoleAdmin)
	_, _ = s.Create(ctx, "bob", "pass", RoleViewer)

	users, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(users) != 2 {
		t.Errorf("expected 2 users, got %d", len(users))
	}
}

func TestUserStore_UpdateRole(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	user, _ := s.Create(ctx, "alice", "pass", RoleViewer)
	if err := s.UpdateRole(ctx, user.ID, RoleAdmin); err != nil {
		t.Fatalf("UpdateRole: %v", err)
	}
	got, _ := s.GetByID(ctx, user.ID)
	if got.Role != RoleAdmin {
		t.Errorf("Role = %q; want admin", got.Role)
	}
}

func TestUserStore_UpdatePassword(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	user, _ := s.Create(ctx, "alice", "oldpass", RoleAdmin)
	if err := s.UpdatePassword(ctx, user.ID, "newpass"); err != nil {
		t.Fatalf("UpdatePassword: %v", err)
	}
	got, err := s.Authenticate(ctx, "alice", "newpass")
	if err != nil {
		t.Fatalf("Authenticate with new password: %v", err)
	}
	if got.ID != user.ID {
		t.Error("wrong user returned")
	}
}

func TestUserStore_Delete(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	user, _ := s.Create(ctx, "alice", "pass", RoleViewer)
	if err := s.Delete(ctx, user.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, err := s.GetByID(ctx, user.ID)
	if err != ErrUserNotFound {
		t.Errorf("expected ErrUserNotFound after delete, got %v", err)
	}
}

func TestUserStore_DeleteNotFound(t *testing.T) {
	s := openTestStore(t)
	err := s.Delete(context.Background(), 999)
	if err != ErrUserNotFound {
		t.Errorf("expected ErrUserNotFound, got %v", err)
	}
}

func TestUserStore_Authenticate(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	_, _ = s.Create(ctx, "alice", "correctpass", RoleAdmin)

	user, err := s.Authenticate(ctx, "alice", "correctpass")
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if user.Username != "alice" {
		t.Errorf("Username = %q; want alice", user.Username)
	}

	_, err = s.Authenticate(ctx, "alice", "wrongpass")
	if err != ErrUserNotFound {
		t.Errorf("expected ErrUserNotFound for wrong password, got %v", err)
	}
}

func TestUserStore_Count(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	n, _ := s.Count(ctx)
	if n != 0 {
		t.Errorf("expected 0 users, got %d", n)
	}

	_, _ = s.Create(ctx, "alice", "pass", RoleAdmin)
	n, _ = s.Count(ctx)
	if n != 1 {
		t.Errorf("expected 1 user, got %d", n)
	}
}

func TestUserStore_InvalidRole(t *testing.T) {
	s := openTestStore(t)
	_, err := s.Create(context.Background(), "alice", "pass", Role("superuser"))
	if err == nil {
		t.Error("expected error for invalid role")
	}
}

func TestIsUniqueViolation(t *testing.T) {
	if isUniqueViolation(sql.ErrNoRows) {
		t.Error("isUniqueViolation(sql.ErrNoRows) = true; want false")
	}
	if isUniqueViolation(nil) {
		t.Error("isUniqueViolation(nil) = true; want false")
	}
	uniqueErr := errors.New("UNIQUE constraint failed: users.username")
	if !isUniqueViolation(uniqueErr) {
		t.Error("isUniqueViolation(UNIQUE constraint failed error) = false; want true")
	}
}

func TestUserStore_CountByRole(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Seed: 2 admins + 1 viewer.
	_, _ = s.Create(ctx, "admin1", "pass", RoleAdmin)
	_, _ = s.Create(ctx, "admin2", "pass", RoleAdmin)
	_, _ = s.Create(ctx, "viewer1", "pass", RoleViewer)

	n, err := s.CountByRole(ctx, RoleAdmin)
	if err != nil {
		t.Fatalf("CountByRole(admin): %v", err)
	}
	if n != 2 {
		t.Errorf("CountByRole(admin) = %d; want 2", n)
	}

	n, err = s.CountByRole(ctx, RoleViewer)
	if err != nil {
		t.Fatalf("CountByRole(viewer): %v", err)
	}
	if n != 1 {
		t.Errorf("CountByRole(viewer) = %d; want 1", n)
	}

	n, err = s.CountByRole(ctx, RoleOperator)
	if err != nil {
		t.Fatalf("CountByRole(operator): %v", err)
	}
	if n != 0 {
		t.Errorf("CountByRole(operator) = %d; want 0", n)
	}
}

func TestUserStore_Authenticate_UnknownUserRunsDummyBcrypt(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	var hashes [][]byte
	orig := compareHash
	compareHash = func(hash, password []byte) error {
		hashes = append(hashes, hash)
		return orig(hash, password)
	}
	t.Cleanup(func() { compareHash = orig })

	_, err := s.Authenticate(ctx, "nobody", "whatever")
	if err != ErrUserNotFound {
		t.Fatalf("expected ErrUserNotFound for unknown user, got %v", err)
	}
	if len(hashes) != 1 {
		t.Fatalf("expected 1 bcrypt comparison on unknown-user path, got %d", len(hashes))
	}
	cost, err := bcrypt.Cost(hashes[0])
	if err != nil {
		t.Fatalf("dummy hash is not a bcrypt hash: %v", err)
	}
	if cost != bcrypt.DefaultCost {
		t.Errorf("dummy hash cost = %d; want %d", cost, bcrypt.DefaultCost)
	}
}
