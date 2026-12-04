package runtimeguard

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNilAndZeroGuardCov(t *testing.T) {
	var g *Guard
	if g.LockPath() != "" {
		t.Fatal("nil guard must report empty lock path")
	}
	if err := g.Close(); err != nil {
		t.Fatalf("nil Close = %v", err)
	}
	zero := &Guard{}
	if err := zero.Close(); err != nil {
		t.Fatalf("zero Close = %v", err)
	}
	if !zero.closed {
		t.Fatal("zero guard should be marked closed")
	}
}

func TestAcquireErrorPathsCov(t *testing.T) {
	dir := t.TempDir()
	fileParent := filepath.Join(dir, "afile")
	if err := os.WriteFile(fileParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	lockIsDir := filepath.Join(dir, "dirlock.db")
	if err := os.Mkdir(lockIsDir+".runtime.lock", 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		path string
		want string
	}{
		{"empty", "", "database path cannot be empty"},
		{"parent is a file", filepath.Join(fileParent, "sub", "db.sqlite"), "failed to create directory for runtime lock"},
		{"lock path is a directory", lockIsDir, "failed to acquire runtime lock"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := Acquire(tc.path)
			if g != nil {
				_ = g.Close()
				t.Fatal("expected nil guard")
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if errors.Is(err, ErrRuntimeAlreadyOwned) {
				t.Fatal("generic failure must not be reported as contention")
			}
		})
	}
}
