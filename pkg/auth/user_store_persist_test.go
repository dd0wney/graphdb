package auth

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func reopen(t *testing.T, dir string) *UserStore {
	t.Helper()
	s := NewUserStore()
	if err := s.LoadUsers(dir); err != nil {
		t.Fatalf("LoadUsers: %v", err)
	}
	s.PersistTo(dir)
	return s
}

// Each field of a user comes back, and an OIDC user is found by its subject. A
// user without that link would get a second account at the next login.
func TestUserStore_AnOIDCUserSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	s := reopen(t, dir)
	info := &OIDCUserInfo{Subject: "sub-1", Issuer: "https://idp", Email: "kim@example.com", EmailVerified: true,
		Name: "Kim", PreferredUsername: "kim", Picture: "https://idp/p.png", Role: RoleEditor}
	user, isNew, err := s.CreateOrUpdateOIDCUser(info, 100)
	if err != nil || !isNew {
		t.Fatalf("first login: new %v, error %v", isNew, err)
	}
	if err := s.RevokeUserTokens(user.ID); err != nil {
		t.Fatalf("RevokeUserTokens: %v", err)
	}
	want, err := s.GetUserByID(user.ID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}

	s = reopen(t, dir)
	got, err := s.GetUserByOIDCSubject("https://idp", "sub-1")
	if err != nil {
		t.Fatalf("GetUserByOIDCSubject: %v", err)
	}
	if *got != *want {
		t.Errorf("after the restart: %+v\nwant %+v", *got, *want)
	}
	if again, isNew, err := s.CreateOrUpdateOIDCUser(info, 200); err != nil || isNew || again.ID != user.ID || again.LastLoginAt != 200 {
		t.Errorf("second login: %+v, new %v, error %v", again, isNew, err)
	}
}

// A login that changes nothing but its time must not write to disk, because it
// would then fail with a full disk.
func TestUserStore_AnUnchangedOIDCLoginDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	s := reopen(t, dir)
	info := &OIDCUserInfo{Subject: "sub-1", Issuer: "https://idp", PreferredUsername: "kim", Role: RoleViewer}
	if _, _, err := s.CreateOrUpdateOIDCUser(info, 100); err != nil {
		t.Fatalf("first login: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, usersFileName+".tmp", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if user, _, err := s.CreateOrUpdateOIDCUser(info, 200); err != nil || user.LastLoginAt != 200 {
		t.Errorf("unchanged login: %+v, error %v", user, err)
	}
	info.Role = RoleAdmin
	if _, _, err := s.CreateOrUpdateOIDCUser(info, 300); !errors.Is(err, ErrUsersNotSaved) {
		t.Errorf("a login with a new role returned %v, want ErrUsersNotSaved", err)
	}
	if user, err := s.GetUserByOIDCSubject("https://idp", "sub-1"); err != nil || user.Role != RoleViewer {
		t.Errorf("the role changed without a save: %+v, error %v", user, err)
	}
}

// The file that v1.16.1 writes has five fields.
func TestUserStore_LoadsAFileOfAnOlderRelease(t *testing.T) {
	dir := t.TempDir()
	old := `[{"id":"u1","username":"kim","password_hash":"h","role":"editor","created_at":7}]`
	if err := os.WriteFile(filepath.Join(dir, usersFileName), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	user, err := reopen(t, dir).GetUserByUsername("kim")
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	if want := (User{ID: "u1", Username: "kim", PasswordHash: "h", Role: RoleEditor, CreatedAt: 7}); *user != want {
		t.Errorf("loaded %+v, want %+v", *user, want)
	}
}

func TestUserStore_ActiveUser(t *testing.T) {
	s := NewUserStore()
	user, err := s.CreateUser("kim", "a-long-password", RoleViewer)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := s.RevokeUserTokens(user.ID); err != nil {
		t.Fatalf("RevokeUserTokens: %v", err)
	}
	for generation, want := range map[int]error{0: ErrTokenRevoked, 1: nil, 2: ErrTokenRevoked} {
		if _, err := s.ActiveUser(user.ID, generation); !errors.Is(err, want) {
			t.Errorf("generation %d: %v, want %v", generation, err, want)
		}
	}
	if _, err := s.ActiveUser("nobody", 0); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("an unknown user: %v", err)
	}
}

// Run with -race. A request reads a user while an administrator changes it, and
// no change of two administrators is lost.
func TestUserStore_ReadersAndWriters(t *testing.T) {
	dir := t.TempDir()
	s := reopen(t, dir)
	user, err := s.CreateUser("kim", "a-long-password", RoleViewer)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	const writers, changes = 4, 20
	var wg sync.WaitGroup
	for range writers {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range changes {
				if err := s.RevokeUserTokens(user.ID); err != nil {
					t.Errorf("RevokeUserTokens: %v", err)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range changes * 10 {
				got, err := s.GetUserByID(user.ID)
				if err != nil || got.Role != RoleViewer || got.TokenGeneration < 0 {
					t.Errorf("GetUserByID: %+v, error %v", got, err)
				}
				_ = s.ListUsers()
			}
		}()
	}
	wg.Wait()
	got, err := reopen(t, dir).GetUserByID(user.ID)
	if err != nil || got.TokenGeneration != writers*changes {
		t.Errorf("after the restart: %+v, error %v, want generation %d", got, err, writers*changes)
	}
}
