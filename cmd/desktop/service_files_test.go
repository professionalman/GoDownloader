package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"downloader/internal/job"
)

func TestShowJobFile_Location(t *testing.T) {
	svc, a, root := newCovService(t, false)
	folder := filepath.Join(root, "My files, 2026")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(folder, "report.pdf")
	outside := filepath.Join(root, "outside.pdf")
	for _, f := range []string{file, outside} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	missingFolder := filepath.Join(root, "gone")

	for _, tc := range []struct {
		name       string
		typ        string
		status     job.JobStatus
		folder     string
		final      string
		wantPath   string
		wantIsFile bool
		wantErr    string
	}{
		{"finished file", job.TypeDownload, job.StatusCompleted, folder, file, file, true, ""},
		{"not finished", job.TypeDownload, job.StatusPaused, folder, "", folder, false, ""},
		{"torrent", job.TypeTorrent, job.StatusCompleted, folder, folder, folder, false, ""},
		{"seeding torrent", job.TypeTorrent, job.StatusSeeding, folder, "", folder, false, ""},
		{"file deleted", job.TypeDownload, job.StatusCompleted, folder, filepath.Join(folder, "x.pdf"), "", false, "The file is no longer in " + folder + "."},
		{"file outside the folder", job.TypeDownload, job.StatusCompleted, folder, outside, "", false, "The file is no longer in " + folder + "."},
		{"escaping path", job.TypeDownload, job.StatusCompleted, folder, folder + `\..\outside.pdf`, "", false, "The file is no longer in " + folder + "."},
		{"folder deleted", job.TypeTorrent, job.StatusCompleted, missingFolder, missingFolder, "", false, "The folder " + missingFolder + " was not found."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := strings.ReplaceAll(tc.name, " ", "-")
			j := &job.Job{ID: id, Source: "https://example.com/a", Status: tc.status, Type: tc.typ, Engine: "native_http",
				DestinationDir: tc.folder, FinalPath: tc.final, CreatedAt: time.Now(), UpdatedAt: time.Now()}
			if err := a.Repo().Create(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			path, isFile, err := svc.jobLocation(id)
			if tc.wantErr != "" {
				if err == nil || !strings.HasSuffix(err.Error(), "] "+tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || path != tc.wantPath || isFile != tc.wantIsFile {
				t.Fatalf("jobLocation = %q, %v, %v", path, isFile, err)
			}
		})
	}
	wantIPCCode(t, svc.ShowJobFile("unknown"), job.ErrJobNotFound)
}

func TestPickFolder_Answers(t *testing.T) {
	if got, err := pickedFolder(`D:\Files`, nil); got != `D:\Files` || err != nil {
		t.Fatalf("chosen: %q, %v", got, err)
	}
	if got, err := pickedFolder("", errors.New("cancelled by user")); got != "" || err != nil {
		t.Fatalf("cancelled: %q, %v", got, err)
	}
	if _, err := pickedFolder("", errors.New("COM failure 0x80004005")); err == nil || strings.Contains(err.Error(), "COM") {
		t.Fatalf("failed: %v", err)
	}

	dir := t.TempDir()
	for in, want := range map[string]string{dir: dir, " " + dir + " ": dir, filepath.Join(dir, "gone"): "", "relative": "", "": ""} {
		if got := existingFolder(in); got != want {
			t.Errorf("existingFolder(%q) = %q, want %q", in, got, want)
		}
	}
}
