package ytdlp

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestManagedJavaScriptRuntimeGoesFirstOnPath(t *testing.T) {
	e := NewEngine("yt-dlp", "")
	if cmd := e.withRuntimeEnv(exec.Command("x")); cmd.Env != nil {
		t.Fatal("no managed runtime: the environment must be inherited unchanged")
	}
	dir := t.TempDir()
	e.SetJavaScriptRuntimeDir(dir)
	cmd := e.withRuntimeEnv(exec.Command("x"))
	var path string
	for _, kv := range cmd.Env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "PATH") {
			path = v
		}
	}
	if !strings.HasPrefix(path, dir+string(os.PathListSeparator)) {
		t.Fatalf("PATH = %q, want %s first", path, dir)
	}
	if len(cmd.Env) != len(os.Environ()) {
		t.Fatal("other environment variables must be kept")
	}
}
