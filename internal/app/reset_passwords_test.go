package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"downloader/internal/database"
	"downloader/internal/mediaauth"
	"downloader/internal/securestore"
)

const resetTestTarget = "reset-test"

// seedSavedPassword creates a database with one password that key protects.
func seedSavedPassword(t *testing.T, key []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "downloader.db")
	db, err := database.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cipher, err := securestore.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	store := securestore.NewStore(database.NewSQLiteSecretRepository(db), cipher)
	if err := store.Put(context.Background(), "settings", "global", "qbittorrent_password", "hunter2"); err != nil {
		t.Fatal(err)
	}
	return path
}

func countSavedPasswords(t *testing.T, path string) int {
	t.Helper()
	db, err := database.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n, err := database.NewSQLiteSecretRepository(db).CountSecrets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestResetSavedPasswords(t *testing.T) {
	t.Setenv(securestore.DefaultLegacyEnvVar, "")
	t.Setenv("GODOWNLOADER_MASTER_KEY", "")
	key, otherKey := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)

	for _, tc := range []struct {
		name    string
		prepare func(p *securestore.MemoryKeyProvider)
		left    int
		wantErr error
	}{
		{"key missing", func(*securestore.MemoryKeyProvider) {}, 0, nil},
		{"key of other data", func(p *securestore.MemoryKeyProvider) { p.SetRawKey(resetTestTarget, otherKey) }, 0, nil},
		{"key damaged", func(p *securestore.MemoryKeyProvider) { p.SetRawKey(resetTestTarget, []byte("short")) }, 0, nil},
		{"key works again", func(p *securestore.MemoryKeyProvider) { p.SetRawKey(resetTestTarget, key) }, 1, nil},
		{"key store unavailable", func(p *securestore.MemoryKeyProvider) { p.SetAvailable(false) }, 1, ErrMasterKey},
		{"key store fails", func(p *securestore.MemoryKeyProvider) { p.SetFailGetKey(errors.New("busy")) }, 1, ErrMasterKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := seedSavedPassword(t, key)
			provider := securestore.NewMemoryKeyProvider()
			tc.prepare(provider)
			keys := securestore.NewMasterKeyManager(provider, resetTestTarget, "")
			err := resetSavedPasswords(context.Background(), path, keys)
			if !errors.Is(err, tc.wantErr) {
				// A nil target only matches a nil error.
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if got := countSavedPasswords(t, path); got != tc.left {
				t.Fatalf("%d saved passwords left, want %d", got, tc.left)
			}
			backup := path + ".before-secret-reset.bak"
			if tc.left == 1 {
				if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected backup: %v", err)
				}
				return
			}
			if got := countSavedPasswords(t, backup); got != 1 {
				t.Fatalf("%d passwords in the backup, want 1", got)
			}
			db, err := database.New(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, _, err := keys.ResolveKey(context.Background(), database.NewSQLiteSecretRepository(db)); err != nil {
				t.Fatalf("the next start still fails: %v", err)
			}
		})
	}
}

func TestResetSavedPasswords_KeepsEverythingWithoutABackup(t *testing.T) {
	t.Setenv(securestore.DefaultLegacyEnvVar, "")
	t.Setenv("GODOWNLOADER_MASTER_KEY", "")
	path := seedSavedPassword(t, bytes.Repeat([]byte{1}, 32))
	if err := os.MkdirAll(filepath.Join(path+".before-secret-reset.bak", "in the way"), 0o755); err != nil {
		t.Fatal(err)
	}
	keys := securestore.NewMasterKeyManager(securestore.NewMemoryKeyProvider(), resetTestTarget, "")
	if err := resetSavedPasswords(context.Background(), path, keys); err == nil {
		t.Fatal("expected an error")
	}
	if got := countSavedPasswords(t, path); got != 1 {
		t.Fatalf("%d saved passwords left without a backup", got)
	}
}

// The reset also removes imported cookies. Videos must keep working without them, although cookies stay chosen.
func TestResetSavedPasswords_VideosWorkWithoutTheCookies(t *testing.T) {
	t.Setenv(securestore.DefaultLegacyEnvVar, "")
	t.Setenv("GODOWNLOADER_MASTER_KEY", "")
	ctx, key := context.Background(), bytes.Repeat([]byte{1}, 32)
	path := seedSavedPassword(t, key)
	withMediaAuth := func(key []byte, use func(*mediaauth.Service)) {
		t.Helper()
		db, err := database.New(path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		cipher, err := securestore.NewCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		store := securestore.NewStore(database.NewSQLiteSecretRepository(db), cipher)
		use(mediaauth.NewService(database.NewSQLiteSettingsRepository(db), store, t.TempDir()))
	}
	withMediaAuth(key, func(s *mediaauth.Service) {
		if _, err := s.ImportCookies(ctx, []byte("# Netscape HTTP Cookie File\n.example.com\tTRUE\t/\tTRUE\t0\tsid\tabc\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpdateSettings(ctx, mediaauth.UpdateSettingsRequest{Mode: mediaauth.ModeCookieFile}); err != nil {
			t.Fatal(err)
		}
	})

	keys := securestore.NewMasterKeyManager(securestore.NewMemoryKeyProvider(), resetTestTarget, "")
	if err := resetSavedPasswords(ctx, path, keys); err != nil {
		t.Fatal(err)
	}
	withMediaAuth(bytes.Repeat([]byte{2}, 32), func(s *mediaauth.Service) {
		args, cleanup, err := s.PrepareAuthArgs(ctx)
		defer cleanup()
		if err != nil || len(args) != 0 {
			t.Fatalf("PrepareAuthArgs = %q, %v", args, err)
		}
	})
}
