//go:build windows

package runtimeguard

import (
	"strings"
	"testing"
)

func TestAcquireRejectsNULPathCov(t *testing.T) {
	// A relative path containing NUL cannot be normalised by the Windows API.
	g, err := Acquire("bad\x00name.db")
	if g != nil || err == nil || !strings.Contains(err.Error(), "failed to normalize database path") {
		t.Fatalf("guard=%v err=%v", g, err)
	}
}
