package auth

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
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
	user, err = s.GetUserByID(user.ID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	present := user.TokenGeneration
	for generation, want := range map[int]error{0: ErrTokenRevoked, present - 1: ErrTokenRevoked, present: nil, present + 1: ErrTokenRevoked} {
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
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	if want, _ := s.GetUserByID(user.ID); *got != *want || got.TokenGeneration < writers*changes {
		t.Errorf("after the restart: %+v, want %+v with a generation of %d or more", got, want, writers*changes)
	}
}

// The provider decides when it changes the role. In between, the decision of an
// administrator here counts, and a login must not take it back.
func TestUserStore_TheLastChangeOfAnOIDCRoleCounts(t *testing.T) {
	dir := t.TempDir()
	s := reopen(t, dir)
	login := func(role string) *User {
		t.Helper()
		s = reopen(t, dir) // each step also survives a restart
		user, _, err := s.CreateOrUpdateOIDCUser(&OIDCUserInfo{Subject: "sub-1", Issuer: "https://idp", PreferredUsername: "kim", Role: role}, 100)
		if err != nil {
			t.Fatalf("login as %s: %v", role, err)
		}
		return user
	}
	admin := login(RoleAdmin)
	viewer := login(RoleViewer)
	if viewer.Role != RoleViewer {
		t.Errorf("the provider made the user a viewer, and the role is %s", viewer.Role)
	}
	if viewer.TokenGeneration == admin.TokenGeneration {
		t.Error("the tokens with the old role are still valid")
	}
	if err := s.UpdateUserRole(viewer.ID, RoleEditor); err != nil {
		t.Fatalf("UpdateUserRole: %v", err)
	}
	if user := login(RoleViewer); user.Role != RoleEditor {
		t.Errorf("a login with no change at the provider set the role to %s, want editor", user.Role)
	}
	if user := login(RoleAdmin); user.Role != RoleAdmin {
		t.Errorf("the provider made the user an administrator, and the role is %s", user.Role)
	}
	if err := s.UpdateUserRole(viewer.ID, RoleViewer); err != nil {
		t.Fatalf("UpdateUserRole: %v", err)
	}
	if user := login(RoleAdmin); user.Role != RoleViewer {
		t.Errorf("a login gave the role back that an administrator removed: %s", user.Role)
	}
}

// After a restore the generation is lower again. A second revocation must not
// reach a value that a token from before the restore has.
func TestUserStore_ARevocationAfterARestore(t *testing.T) {
	dir := t.TempDir()
	s := reopen(t, dir)
	user, err := s.CreateUser("kim", "a-long-password", RoleViewer)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	backup, err := os.ReadFile(filepath.Join(dir, usersFileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeUserTokens(user.ID); err != nil {
		t.Fatalf("RevokeUserTokens: %v", err)
	}
	afterFirst, err := s.GetUserByID(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, usersFileName), backup, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // the generation has a step of one second
	s = reopen(t, dir)
	if err := s.RevokeUserTokens(user.ID); err != nil {
		t.Fatalf("RevokeUserTokens: %v", err)
	}
	if _, err := s.ActiveUser(user.ID, afterFirst.TokenGeneration); !errors.Is(err, ErrTokenRevoked) {
		t.Errorf("a token from before the restore: %v, want ErrTokenRevoked", err)
	}
}
