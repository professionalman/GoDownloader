package applog

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
)

const crashChildEnv = "APPLOG_TEST_CRASH_DIR"

// A panic in a background goroutine ends the process without any chance to log. The next start finds what happened,
// without the user's name in it.
func TestCaptureCrashes(t *testing.T) {
	if dir := os.Getenv(crashChildEnv); dir != "" {
		if _, err := CaptureCrashes(dir, NewRedactor("")); err != nil {
			t.Fatal(err)
		}
		go func() { panic(`cannot read C:\Users\Alice\file.bin`) }()
		select {}
	}

	dir := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestCaptureCrashes$")
	child.Env = append(os.Environ(), crashChildEnv+"="+dir)
	if out, err := child.CombinedOutput(); err == nil {
		t.Fatalf("the child did not crash:\n%s", out)
	}

	t.Cleanup(func() { _ = debug.SetCrashOutput(nil, debug.CrashOptions{}) })
	redactor := NewRedactor(`C:\Users\Alice`)
	if crashed, err := CaptureCrashes(dir, redactor); err != nil || !crashed {
		t.Fatalf("crash of the previous run not reported: %v %v", crashed, err)
	}
	last, err := os.ReadFile(filepath.Join(dir, PreviousCrashFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(last), `cannot read %USERPROFILE%\file.bin`) || !strings.Contains(string(last), "goroutine ") {
		t.Fatalf("crash details = %s", last)
	}
	if strings.Contains(string(last), "Alice") {
		t.Fatal("crash details contain the user name")
	}

	if crashed, err := CaptureCrashes(dir, redactor); err != nil || crashed {
		t.Fatalf("the same crash was reported twice: %v %v", crashed, err)
	}
	if again, _ := os.ReadFile(filepath.Join(dir, PreviousCrashFileName)); string(again) != string(last) {
		t.Fatal("a normal start changed the details of the last crash")
	}
}

func TestRedactMagnetLinks(t *testing.T) {
	r := NewRedactor("")
	r.RegisterSecret("Private")
	for _, in := range []string{
		`source=magnet:?xt=urn:btih:0123456789abcdef&dn=Private+File&tr=https%3A%2F%2Ftracker.example%2Fpasskey%2Fannounce end`,
		`source=magnet:?xt=urn:btih:0123456789abcdef&dn=Bob's Private File&tr=https://tracker.example/passkey/announce end`,
		`{"source":"MAGNET:?xt=urn:btih:0123456789abcdef\u0026tr=https://tracker.example/passkey"} end`,
		`source=magnet:?dn=Bob's Private File&xt=urn:btih:0123456789abcdef end`,
	} {
		got := r.Redact(in)
		if !strings.Contains(got, "magnet:?<redacted>") || !strings.HasSuffix(got, " end") {
			t.Errorf("Redact(%q) = %q", in, got)
		}
		for _, private := range []string{"0123456789", "File", "tracker.example", "passkey"} {
			if strings.Contains(got, private) {
				t.Errorf("Redact(%q) = %q still contains %q", in, got, private)
			}
		}
	}
	if got := r.Redact("a magnet: not a link"); got != "a magnet: not a link" {
		t.Errorf("ordinary text changed: %q", got)
	}
}
