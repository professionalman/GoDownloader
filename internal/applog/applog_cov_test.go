package applog

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegisterSecretIgnoresShortAndDuplicatesCov(t *testing.T) {
	r := NewRedactor("")
	r.RegisterSecret("  abc ") // too short after trim
	r.RegisterSecret("secret")
	r.RegisterSecret(" secret ")
	r.RegisterSecret("secretlonger")
	if len(r.secrets) != 2 || r.secrets[0] != "secretlonger" || r.secrets[1] != "secret" {
		t.Fatalf("secrets = %v", r.secrets)
	}
	if got := r.Redact("abc secretlonger secret"); got != "abc <redacted> <redacted>" {
		t.Fatalf("got %q", got)
	}
}

func TestRedactProfilePathCov(t *testing.T) {
	cases := []struct{ text, profile, want string }{
		{"abc", "", "abc"},
		{"abc", `C:\Users\Bob`, "abc"},
		{`C:\Users\Bob\a and c:\users\bob\b`, `C:\USERS\BOB\`, `%USERPROFILE%\a and %USERPROFILE%\b`},
		{`"C:\\Users\\Bob\\Videos\\x.mp4"`, `C:\Users\bob`, `"%USERPROFILE%\\Videos\\x.mp4"`},
		{`C:\Users\B+b (x)\a`, `C:\Users\B+b (x)`, `%USERPROFILE%\a`},
	}
	for _, tc := range cases {
		if got := NewRedactor(tc.profile).Redact(tc.text); got != tc.want {
			t.Errorf("Redact(%q) with profile %q = %q want %q", tc.text, tc.profile, got, tc.want)
		}
	}
}

func TestOpenRotatingFileDefaultsAndErrorsCov(t *testing.T) {
	dir := t.TempDir()
	r, err := OpenRotatingFile(filepath.Join(dir, "logs"), 0, -3, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.maxBytes != DefaultMaxBytes || r.keep != 0 || r.redactor == nil {
		t.Fatalf("defaults not applied: max=%d keep=%d", r.maxBytes, r.keep)
	}
	// A URL with both userinfo and a query is covered by TestRedactQueryAfterUserinfoOrSecret.
	if _, err := r.Write([]byte("https://h/x?tok=1 ftp://u:p@h/\n")); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "logs", FileName))
	if string(data) != "https://h/x?<redacted> ftp://<redacted>@h/\n" {
		t.Fatalf("data = %q", data)
	}

	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRotatingFile(filepath.Join(blocker, "sub"), 10, 1, nil); err == nil || !strings.Contains(err.Error(), "create log directory") {
		t.Fatalf("err = %v", err)
	}

	dirAsFile := filepath.Join(dir, "dirlog")
	if err := os.MkdirAll(filepath.Join(dirAsFile, FileName), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRotatingFile(dirAsFile, 10, 1, nil); err == nil || !strings.Contains(err.Error(), "open log file") {
		t.Fatalf("err = %v", err)
	}
}

func TestRotateWithKeepZeroDiscardsOldContentCov(t *testing.T) {
	dir := t.TempDir()
	r, err := OpenRotatingFile(dir, 10, 0, NewRedactor(""))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, line := range []string{"first-line\n", "second\n"} {
		if n, err := r.Write([]byte(line)); err != nil || n != len(line) {
			t.Fatalf("write %q: n=%d err=%v", line, n, err)
		}
	}
	data, _ := os.ReadFile(filepath.Join(dir, FileName))
	if string(data) != "second\n" {
		t.Fatalf("data = %q", data)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName+".1")); !os.IsNotExist(err) {
		t.Fatal("keep=0 must not create rotated files")
	}
}

func TestWriteReopensAfterCloseAndReportsErrorsCov(t *testing.T) {
	dir := t.TempDir()
	r, err := OpenRotatingFile(dir, 1<<20, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	if _, err := r.Write([]byte("after close\n")); err != nil {
		t.Fatalf("write after close = %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, FileName)); string(data) != "after close\n" {
		t.Fatalf("data = %q", data)
	}

	// Underlying file closed behind the writer's back: the write error is reported.
	_ = r.f.Close()
	if n, err := r.Write([]byte("x")); err == nil || n != 0 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	r.f = nil

	// Reopen fails when the log path has become a directory.
	if err := os.Remove(filepath.Join(dir, FileName)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, FileName, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if n, err := r.Write([]byte("y")); err == nil || n != 0 || !strings.Contains(err.Error(), "open log file") {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestTeeCov(t *testing.T) {
	dir := t.TempDir()
	red := NewRedactor("")
	red.RegisterSecret("hunter22")
	f, err := OpenRotatingFile(dir, 1<<20, 1, red)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if w := Tee(f, nil); w != f {
		t.Fatal("Tee with nil writer must return the file itself")
	}
	var other bytes.Buffer
	w := Tee(f, &other)
	n, err := w.Write([]byte("pw=hunter22\n"))
	if err != nil || n != len("pw=hunter22\n") {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if other.String() != "pw=<redacted>\n" {
		t.Fatalf("other = %q", other.String())
	}
	if data, _ := os.ReadFile(filepath.Join(dir, FileName)); string(data) != "pw=<redacted>\n" {
		t.Fatalf("file = %q", data)
	}
}

func TestRedactQueryAfterUserinfoOrSecret(t *testing.T) {
	r := NewRedactor("")
	r.RegisterSecret("pathsecret")
	cases := map[string]string{
		"https://user:pw@host/p?token=SECRET":   "https://<redacted>@host/p?<redacted>",
		"https://host/pathsecret/x?sig=SECRET":  "https://host/<redacted>/x?<redacted>",
		"see https://u:p@h/a?b=SECRET and more": "see https://<redacted>@h/a?<redacted> and more",
	}
	for in, want := range cases {
		if got := r.Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}
