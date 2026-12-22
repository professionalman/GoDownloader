package ytdlp

import (
	"strings"
	"testing"
)

func TestMaintenancePendingTracksExclusiveGate(t *testing.T) {
	e := NewEngine("", "")
	if e.MaintenancePending() {
		t.Fatal("fresh engine reports maintenance")
	}
	release, err := e.TryExclusive()
	if err != nil {
		t.Fatal(err)
	}
	if !e.MaintenancePending() {
		t.Fatal("exclusive maintenance not reported")
	}
	if _, err := e.AcquireUse(); err == nil {
		t.Fatal("shared use allowed during maintenance")
	}
	release()
	if e.MaintenancePending() {
		t.Fatal("maintenance still reported after release")
	}
}

func TestJSRuntimeHint(t *testing.T) {
	hinted := []string{
		"WARNING: [youtube] No supported JavaScript runtime could be found.\nERROR: [youtube] abc: Requested format is not available",
		"ERROR: [youtube] abc: n challenge solving failed: Some formats may be missing",
		"ERROR: Signature solving failed",
		"ERROR: install yt-dlp-ejs or pass --remote-components",
	}
	for _, stderr := range hinted {
		msg := cleanError(stderr)
		if !strings.Contains(msg, "JavaScript runtime") || !strings.Contains(msg, "Settings > Dependencies") {
			t.Errorf("expected runtime hint for %q, got %q", stderr, msg)
		}
	}
	plain := "ERROR: [generic] Unsupported URL: https://example.com"
	if msg := cleanError(plain); strings.Contains(msg, "JavaScript") || msg != "[generic] Unsupported URL: https://example.com" {
		t.Errorf("unrelated error altered: %q", msg)
	}
}

func TestSignInHint(t *testing.T) {
	blocked := []string{
		"ERROR: [youtube] abc: Sign in to confirm you're not a bot. Use --cookies-from-browser or --cookies for the authentication.",
		"ERROR: [vimeo] 1: The web client only works when logged-in. Use --cookies, --cookies-from-browser, --username and --password",
		"ERROR: [Reddit] x: Account authentication is required. Use --cookies-from-browser or --cookies for the authentication.",
	}
	for _, stderr := range blocked {
		msg := cleanError(stderr)
		if !strings.Contains(msg, "Settings > Media Auth") || strings.Count(msg, "signed in to this site") != 1 {
			t.Errorf("expected one sign-in hint for %q, got %q", stderr, msg)
		}
	}
	if msg := cleanError("ERROR: unable to download video data: HTTP Error 403: Forbidden"); strings.Contains(msg, "Media Auth") {
		t.Errorf("plain 403 got a sign-in hint: %q", msg)
	}
	if msg := cleanError("ERROR: ffmpeg is not installed"); !strings.Contains(msg, "Install FFmpeg in Settings > Dependencies") {
		t.Errorf("ffmpeg hint not updated: %q", msg)
	}
}
