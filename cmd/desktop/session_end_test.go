package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"downloader/internal/job"
)

func TestSessionEnd_OnlyARealEndStops(t *testing.T) {
	var stopped, exited int
	intercept := sessionEndInterceptor(
		func(context.Context) error { stopped++; return nil },
		func(code int) { exited++ })

	if _, handled := intercept(1, 0x0010 /* WM_CLOSE */, 1, 0); handled {
		t.Fatal("another message was taken from Wails")
	}
	if _, handled := intercept(1, wmEndSession, 0, 0); !handled || stopped != 0 || exited != 0 {
		t.Fatalf("cancelled shutdown: handled=%v stopped=%d exited=%d", handled, stopped, exited)
	}
	if _, handled := intercept(1, wmEndSession, 1, 0); !handled || stopped != 1 || exited != 1 {
		t.Fatalf("shutdown: handled=%v stopped=%d exited=%d", handled, stopped, exited)
	}
}

func TestStopWithin_ReturnsAlthoughTheWorkHangs(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	asked := make(chan struct{})
	err := stopWithin(time.Millisecond, 50*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done() // the workers are told to hurry before the limit
		close(asked)
		<-release
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	<-asked
}

// Signing out in the middle of a download keeps what was downloaded, and the next start goes on from there.
func TestSessionEnd_DownloadContinuesAtTheNextStart(t *testing.T) {
	content := make([]byte, 2<<20)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	files := &gatedFileServer{content: content}
	srv := httptest.NewServer(files)
	t.Cleanup(srv.Close)
	root := t.TempDir()
	core := startCoreForTest(t, root)
	ctx := context.Background()
	created, err := core.App().Manager().Create(ctx, srv.URL+"/file.bin")
	if err != nil {
		t.Fatal(err)
	}
	waitForJob(t, core, created.ID, func(j *job.Job) bool { return j.CompletedBytes >= int64(len(content)/2) })

	lifecycle := NewDesktopLifecycle()
	lifecycle.SetTrayConfigured(true)
	lifecycle.SetWailsContext(nil, nil, core.App())
	exited := false
	sessionEndInterceptor(lifecycle.saveAndStop, func(int) { exited = true })(1, wmEndSession, 1, 0)
	if !exited {
		t.Fatal("the process did not end")
	}
	if lifecycle.ShouldHideOnClose() {
		t.Fatal("a window would still hide to the tray")
	}
	if err := core.Shutdown(30 * time.Second); err != nil { // joins the stop, should this machine have been too slow
		t.Logf("shutdown: %v", err)
	}

	files.release()
	next := startCoreForTest(t, root)
	done := waitForJob(t, next, created.ID, func(j *job.Job) bool {
		return j.Status == job.StatusCompleted || j.Status == job.StatusFailed
	})
	if got, err := os.ReadFile(filepath.Join(root, "downloads", "file.bin")); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("status %s (%s), file differs: %v", done.Status, done.Error, err)
	}
	resumed := false
	for _, r := range files.rangeHeaders() {
		resumed = resumed || (r != "" && r != "bytes=0-")
	}
	if !resumed {
		t.Fatalf("the download began again: %q", files.rangeHeaders())
	}
}

func waitForJob(t *testing.T, core *desktopCore, id string, ready func(*job.Job) bool) *job.Job {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		j, err := core.App().Manager().Get(context.Background(), id)
		if err == nil && ready(j) {
			return j
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out; last job %+v, %v", j, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
