package applog

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedactor(t *testing.T) {
	r := NewRedactor(`C:\Users\Alice`)
	r.RegisterSecret("obs2-disposable-secret")
	r.RegisterSecret("pw") // too short: ignored
	cases := []struct{ in, mustNot, must string }{
		{`aria2 secret obs2-disposable-secret rejected`, "obs2-disposable-secret", "<redacted>"},
		{`params ["token:abc123XYZ", "gid"]`, "abc123XYZ", "token:<redacted>"},
		{`GET https://user:hunter22@example.com/a/b.bin`, "hunter22", "https://<redacted>@example.com/a/b.bin"},
		{`source https://cdn.example.com/f.zip?sig=SECRETSIG&exp=1 done`, "SECRETSIG", "https://cdn.example.com/f.zip?<redacted> done"},
		{`writing C:\Users\Alice\AppData\Roaming\GoDownloader\data`, `Alice`, `%USERPROFILE%\AppData\Roaming`},
		{`writing c:/users/alice/AppData/x`, `alice`, `%USERPROFILE%/AppData/x`},
		{`dial tcp 127.0.0.1:6800: connection refused`, "<redacted>", "127.0.0.1:6800"},
	}
	for _, c := range cases {
		got := r.Redact(c.in)
		if strings.Contains(got, c.mustNot) || !strings.Contains(got, c.must) {
			t.Errorf("Redact(%q) = %q (must not contain %q, must contain %q)", c.in, got, c.mustNot, c.must)
		}
	}
	if got := r.Redact("pw is fine"); got != "pw is fine" {
		t.Errorf("short secret mangled text: %q", got)
	}
}

func TestRotatingFile_RedactsAndRotates(t *testing.T) {
	dir := t.TempDir()
	red := NewRedactor("")
	red.RegisterSecret("supersecret")
	f, err := OpenRotatingFile(dir, 200, 2, red)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	var stderr bytes.Buffer
	logger := log.New(Tee(f, &stderr), "", 0)
	for i := 0; i < 30; i++ {
		logger.Printf("line %02d with supersecret inside", i)
	}
	if strings.Contains(stderr.String(), "supersecret") {
		t.Fatal("secret reached the tee'd stderr")
	}
	var all strings.Builder
	for _, name := range []string{FileName, FileName + ".1", FileName + ".2"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(data) > 200 {
			t.Fatalf("%s exceeds its cap: %d bytes", name, len(data))
		}
		all.Write(data)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName+".3")); !os.IsNotExist(err) {
		t.Fatal("more rotated files kept than configured")
	}
	if strings.Contains(all.String(), "supersecret") {
		t.Fatal("secret written to the log file")
	}
	if !strings.Contains(all.String(), "line 29") {
		t.Fatal("latest line missing")
	}
}

func TestRotatingFile_AppendsAcrossOpens(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 2; i++ {
		f, err := OpenRotatingFile(dir, 0, DefaultKeep, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte("start\n"))
		f.Close()
	}
	data, _ := os.ReadFile(filepath.Join(dir, FileName))
	if strings.Count(string(data), "start") != 2 {
		t.Fatalf("log not appended across runs: %q", data)
	}
}

func TestDisabled(t *testing.T) {
	t.Setenv(DisableEnv, "off")
	if !Disabled() {
		t.Fatal("off must disable")
	}
	t.Setenv(DisableEnv, "")
	if Disabled() {
		t.Fatal("default must be enabled")
	}
}
