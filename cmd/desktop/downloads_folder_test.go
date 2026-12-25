package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"downloader/internal/database"
	"downloader/internal/job"
	"downloader/internal/settings"
)

func TestChooseDownloadDir(t *testing.T) {
	newDatabase := func(t *testing.T, dbPath string, change func(db *database.DB)) {
		t.Helper()
		db, err := database.New(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if change != nil {
			change(db)
		}
	}
	write := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, dataRoot, dbPath, downloads string)
		isNew   bool
	}{
		{"nothing yet", func(*testing.T, string, string, string) {}, true},
		{"empty old folder", func(t *testing.T, dataRoot, _, _ string) {
			if err := os.MkdirAll(filepath.Join(dataRoot, "downloads"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"first start ended early", func(t *testing.T, _, dbPath, _ string) { newDatabase(t, dbPath, nil) }, true},
		{"file in the old folder", func(t *testing.T, dataRoot, _, _ string) {
			write(t, filepath.Join(dataRoot, "downloads", "Music", "song.mp3"))
		}, false},
		{"has downloads", func(t *testing.T, _, dbPath, _ string) {
			newDatabase(t, dbPath, func(db *database.DB) {
				j := &job.Job{ID: "a", Source: "https://example.com/a", Status: job.StatusCompleted, Type: job.TypeDownload, CreatedAt: time.Now(), UpdatedAt: time.Now()}
				if err := database.NewSQLiteJobRepository(db).Create(context.Background(), j); err != nil {
					t.Fatal(err)
				}
			})
		}, false},
		{"chose a folder", func(t *testing.T, _, dbPath, _ string) {
			newDatabase(t, dbPath, func(db *database.DB) {
				repo := database.NewSQLiteSettingsRepository(db)
				if err := repo.Set(context.Background(), settings.KeyDefaultDownloadDirectory, `D:\Files`); err != nil {
					t.Fatal(err)
				}
			})
		}, false},
		{"unreadable database", func(t *testing.T, _, dbPath, _ string) { write(t, dbPath) }, false},
		{"DOWNLOAD_DIR is set", func(t *testing.T, _, _, _ string) { t.Setenv("DOWNLOAD_DIR", t.TempDir()) }, false},
		{"Downloads cannot be written", func(t *testing.T, _, _, downloads string) {
			write(t, filepath.Join(downloads, "GoDownloader")) // a file in the place of the folder
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DOWNLOAD_DIR", "")
			dataRoot, downloads := filepath.Join(t.TempDir(), "GoDownloader"), t.TempDir()
			if err := os.MkdirAll(dataRoot, 0o755); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(dataRoot, "downloader.db")
			tc.prepare(t, dataRoot, dbPath, downloads)

			dir, isNew := chooseDownloadDir(dataRoot, dbPath, func() (string, error) { return downloads, nil })
			want := filepath.Join(dataRoot, "downloads")
			if tc.isNew {
				want = filepath.Join(downloads, "GoDownloader")
				if left, err := os.ReadDir(want); err != nil || len(left) != 0 {
					t.Fatalf("new folder: %v %v", left, err)
				}
			}
			if dir != want || isNew != tc.isNew {
				t.Fatalf("chooseDownloadDir = %q, %v; want %q, %v", dir, isNew, want, tc.isNew)
			}
		})
	}

	t.Run("Downloads unknown", func(t *testing.T) {
		t.Setenv("DOWNLOAD_DIR", "")
		dataRoot := t.TempDir()
		dir, isNew := chooseDownloadDir(dataRoot, filepath.Join(dataRoot, "downloader.db"), func() (string, error) { return "", errors.New("no folder") })
		if isNew || dir != filepath.Join(dataRoot, "downloads") {
			t.Fatalf("chooseDownloadDir = %q, %v", dir, isNew)
		}
	})
}

// The folder of a new user is stored, so a later start finds it even when Downloads has moved, and a folder the user
// has chosen in the meantime is not replaced.
func TestNewDownloadFolderIsRemembered(t *testing.T) {
	t.Setenv("DOWNLOAD_DIR", "")
	root := t.TempDir()
	core := startCoreForTest(t, root)
	ctx, st := context.Background(), core.App().Settings()
	first := filepath.Join(root, "Downloads", "GoDownloader")
	for _, dir := range []string{first, filepath.Join(root, "elsewhere")} {
		if err := st.AdoptDefaultDownloadDirectory(ctx, dir); err != nil {
			t.Fatal(err)
		}
		if got := core.App().Manager().GetEffectiveDefaultDownloadDir(ctx); got != first {
			t.Fatalf("download folder %q, want %q", got, first)
		}
	}
	if err := core.Shutdown(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	info, err := database.Inspect(filepath.Join(root, "downloader.db"))
	if err != nil || info.DownloadDirectory != first {
		t.Fatalf("Inspect = %+v, %v", info, err)
	}
}

// The message at the first close comes once, not once per start.
func TestTrayHintIsRemembered(t *testing.T) {
	root, ctx := t.TempDir(), context.Background()
	core := startCoreForTest(t, root)
	if shown, err := core.App().Settings().TrayHintShown(ctx); err != nil || shown {
		t.Fatalf("new user: shown = %v, %v", shown, err)
	}
	if err := core.App().Settings().SetTrayHintShown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := core.Shutdown(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if shown, err := startCoreForTest(t, root).App().Settings().TrayHintShown(ctx); err != nil || !shown {
		t.Fatalf("after a restart: shown = %v, %v", shown, err)
	}
}
