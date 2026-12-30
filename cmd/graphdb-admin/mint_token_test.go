package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dd0wney/graphdb/pkg/auth"
)

// The server refuses a token of an unknown ID and of an old generation, so a
// token for a stored user needs both values from the data directory.
func TestMintToken_ForAStoredUser(t *testing.T) {
	dir := t.TempDir()
	store := auth.NewUserStore()
	store.PersistTo(filepath.Join(dir, "auth"))
	user, err := store.CreateUser("admin", "a-long-password", auth.RoleAdmin)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := store.ChangePassword(user.ID, "another-password"); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}

	stored, err := storedUser(dir, "admin")
	if err != nil {
		t.Fatalf("storedUser: %v", err)
	}
	token, err := mintToken(testSecret, stored.ID, "admin", auth.RoleAdmin, "", stored.TokenGeneration, time.Hour)
	if err != nil {
		t.Fatalf("mintToken: %v", err)
	}
	manager, err := auth.NewJWTManager(testSecret, time.Hour, time.Hour)
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}
	claims, err := manager.ValidateToken(t.Context(), token)
	if err != nil {
		t.Fatalf("ValidateToken: %v", err)
	}
	if _, err := store.ActiveUser(claims.UserID, claims.TokenGeneration); err != nil {
		t.Errorf("the server refuses the token: %v", err)
	}

	if _, err := storedUser(dir, "nobody"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("an unknown user: %v, want ErrUserNotFound", err)
	}
	if _, err := storedUser(filepath.Join(dir, "other"), "admin"); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("a wrong directory: %v, want ErrUserNotFound", err)
	}
}
