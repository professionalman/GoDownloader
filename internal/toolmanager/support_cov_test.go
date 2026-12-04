package toolmanager

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAcquisitionErrorCodeAndMessageCov(t *testing.T) {
	cases := []struct {
		err  error
		code string
		msg  string
	}{
		{nil, "", ""},
		{ErrUnsupportedPlatform, "UNSUPPORTED_PLATFORM", "only available on Windows"},
		{fmt.Errorf("wrap: %w", ErrRestartRequired), "RESTART_REQUIRED", "start it again"},
		{ErrAcquisitionInProgress, "ACQUISITION_IN_PROGRESS", "already running"},
		{ErrToolInUse, "TOOL_IN_USE", "in use by an active"},
		{ErrUntrustedSigningKey, "UNTRUSTED_SIGNING_KEY", "trusted yt-dlp signing key"},
		{ErrInvalidSignature, "INVALID_SIGNATURE", "signature could not be verified"},
		{ErrHashMismatch, "HASH_MISMATCH", "signed checksum"},
		{ErrDowngradeRefused, "DOWNGRADE_REFUSED", "older than the installed"},
		{ErrInvalidRelease, "INVALID_RELEASE", "release information was invalid"},
		{ErrAcquisitionNetwork, "NETWORK_FAILURE", "Could not download"},
		{ErrActivationFailed, "ACTIVATION_FAILED", "could not be installed"},
		{errors.New(`C:\secret\path failure`), "ACTIVATION_FAILED", "could not be installed"},
	}
	for _, tc := range cases {
		code := AcquisitionErrorCode(tc.err)
		if code != tc.code {
			t.Errorf("code(%v) = %q, want %q", tc.err, code, tc.code)
			continue
		}
		if tc.code == "" {
			continue
		}
		msg := AcquisitionErrorMessage(code)
		if !strings.Contains(msg, tc.msg) || strings.Contains(msg, `C:\`) {
			t.Errorf("message(%q) = %q, want containing %q", code, msg, tc.msg)
		}
	}
	if got := AcquisitionErrorMessage("SOMETHING_NEW"); !strings.Contains(got, "previous version") {
		t.Errorf("default message = %q", got)
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestSanitizeNetErrorCov(t *testing.T) {
	signed := "https://objects.example.com/asset?X-Amz-Signature=SECRET"
	cases := []struct {
		name string
		in   error
		want string
	}{
		{"cancelled", fmt.Errorf("x: %w", context.Canceled), "release download failed: cancelled"},
		{"deadline", context.DeadlineExceeded, "release download failed: timed out"},
		{"url timeout", &url.Error{Op: "Get", URL: signed, Err: timeoutErr{}}, "release download failed: request to objects.example.com timed out"},
		{"url net error", &url.Error{Op: "Get", URL: signed, Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, "release download failed: connection to objects.example.com failed"},
		{"url other", &url.Error{Op: "Get", URL: signed, Err: errors.New("tls: bad")}, "release download failed: request to objects.example.com failed"},
		{"url unparsable", &url.Error{Op: "Get", URL: "://", Err: errors.New("x")}, "release download failed: request to  failed"},
		{"plain", errors.New("boom " + signed), "release download failed: request failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeNetError(tc.in)
			if !errors.Is(got, ErrAcquisitionNetwork) || got.Error() != tc.want || strings.Contains(got.Error(), "SECRET") {
				t.Fatalf("got %v, want %q", got, tc.want)
			}
		})
	}
	if sanitizeNetError(nil) != nil {
		t.Fatal("nil must stay nil")
	}
	inner := fmt.Errorf("%w: host evil.example is not an allowed release host", ErrAcquisitionNetwork)
	if got := sanitizeNetError(&url.Error{Op: "Get", URL: signed, Err: inner}); got != inner {
		t.Fatalf("already-classified inner error must be passed through, got %v", got)
	}
}

func TestCompareYtdlpVersionsCov(t *testing.T) {
	cases := []struct {
		a, b    string
		want    int
		wantErr bool
	}{
		{"2025.01.02", "2025.01.02", 0, false},
		{"2025.01.02", "2025.01.02.1", -1, false},
		{"2025.12.31", "2025.01.01", 1, false},
		{"bogus", "2025.01.01", 0, true},
		{"2025.01.01", "2025.13.01", 0, true},
		{"2025.01.01", "2025.01.32", 0, true},
	}
	for _, tc := range cases {
		got, err := compareYtdlpVersions(tc.a, tc.b)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("compare(%q,%q) = %d,%v", tc.a, tc.b, got, err)
		}
		if err != nil && !errors.Is(err, ErrInvalidRelease) {
			t.Errorf("error must be ErrInvalidRelease: %v", err)
		}
	}
}

func TestNameHelpersCov(t *testing.T) {
	if runtime.GOOS == "windows" {
		for in, want := range map[string]string{"yt-dlp": "yt-dlp.exe", "ffmpeg.EXE": "ffmpeg.EXE", "aria2c.exe": "aria2c.exe"} {
			if got := exeName(in); got != want {
				t.Errorf("exeName(%q) = %q", in, got)
			}
		}
		if executableName("ffprobe") != "ffprobe.exe" {
			t.Error("executableName must add .exe on Windows")
		}
	} else if exeName("yt-dlp") != "yt-dlp" || executableName("ffprobe") != "ffprobe" {
		t.Error("no suffix expected off Windows")
	}
	for in, want := range map[string]string{
		DependencySourceUserConfigured:  "configured",
		DependencySourceAlongsideFFmpeg: "FFmpeg folder",
		DependencySourceSystemPath:      "system PATH",
		DependencySourceNone:            "expected",
		"":                              "expected",
	} {
		if got := sourceLabel(in); got != want {
			t.Errorf("sourceLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveAllWithNothingInstalledCov(t *testing.T) {
	m := New(filepath.Join(t.TempDir(), "data"), newMockExecutionRepo())
	m.lookPathFn = func(string) (string, error) { return "", errors.New("not on PATH") }
	m.execCommandFn = nil // any attempt to execute a tool would panic
	m.probeQBitFn = func(context.Context, string) (string, error) { return "", errors.New("unreachable") }
	m.probeAria2Fn = func(context.Context, string) (string, error) { return "", errors.New("unreachable") }
	m.platformSupportedFn = func() bool { return false }

	all := m.ResolveAll(context.Background())
	for _, tool := range []string{ToolYtdlp, ToolFFmpeg, ToolAria2, ToolQBittorrent} {
		info, ok := all[tool]
		if !ok {
			t.Fatalf("ResolveAll missing %s: %v", tool, all)
		}
		if info.Available() {
			t.Errorf("%s must not be available: %+v", tool, info)
		}
	}
	if _, err := m.Resolve(context.Background(), "wget"); !errors.Is(err, ErrToolNotFound) || !strings.Contains(err.Error(), "wget") {
		t.Fatalf("unknown tool err %v", err)
	}
	// GetAll returns copies.
	all[ToolYtdlp].Status = "tampered"
	if m.Get(ToolYtdlp).Status == "tampered" {
		t.Fatal("GetAll must return copies")
	}
}
