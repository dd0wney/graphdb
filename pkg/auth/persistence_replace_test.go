package auth

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// A backup opens these files and reads them later. A save must therefore make a
// new file and not write into the one that is open.
func TestSave_DoesNotChangeAnOpenFile(t *testing.T) {
	users, keys := NewUserStore(), NewAPIKeyStore()
	if _, err := users.CreateUser("first", "a-long-password-1", RoleAdmin); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	for name, save := range map[string]func(dir string) error{
		usersFileName:   users.SaveUsers,
		apiKeysFileName: keys.SaveAPIKeys,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := save(dir); err != nil {
				t.Fatalf("first save: %v", err)
			}
			path := filepath.Join(dir, name)
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			open, err := os.Open(path)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = open.Close() }()

			if name == usersFileName {
				if _, err := users.CreateUser("second", "a-long-password-2", RoleViewer); err != nil {
					t.Fatalf("CreateUser: %v", err)
				}
			} else if _, _, err := keys.CreateKey("u", "k", []string{"read"}, 0); err != nil {
				t.Fatalf("CreateKey: %v", err)
			}
			if err := save(dir); err != nil {
				t.Fatalf("second save: %v", err)
			}

			got, err := io.ReadAll(open)
			if err != nil {
				t.Fatalf("read the open file: %v", err)
			}
			if string(got) != string(want) {
				t.Errorf("the open file changed: %d bytes before the save, %d after it", len(want), len(got))
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("mode %v (error %v), want 0600", info.Mode().Perm(), err)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Errorf("the directory holds %v (error %v), want the one file", entries, err)
			}
		})
	}
}

// Two saves at once share one temporary name, and the older state must not be
// the one that is published last.
func TestSaveUsers_Concurrent(t *testing.T) {
	dir := t.TempDir()
	users := NewUserStore()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := users.CreateUser("user-"+string(rune('a'+i)), "a-long-password", RoleViewer); err != nil {
				t.Errorf("CreateUser: %v", err)
			}
			for range 20 {
				if err := users.SaveUsers(dir); err != nil {
					t.Errorf("SaveUsers: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	data, err := os.ReadFile(filepath.Join(dir, usersFileName))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var saved []persistedUser
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("the file is not valid: %v", err)
	}
	if len(saved) != 8 {
		t.Errorf("the file has %d users, want 8", len(saved))
	}
}
