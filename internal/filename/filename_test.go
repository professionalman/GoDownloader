package filename

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSafe(t *testing.T) {
	for name, want := range map[string]string{
		"a.txt": "a.txt", `..\..\evil.exe`: "evil.exe", "../../etc/passwd": "passwd", "a:b?.txt": "a_b_.txt",
		"con.txt": "_con.txt", " x . ": "x", "..": "", "": "", "a/": "", "gpj.\u202eexe": "gpj.exe", "tab\there": "tabhere",
	} {
		if got := Safe(name); got != want {
			t.Errorf("%q became %q, want %q", name, got, want)
		}
	}
	if got := Safe(strings.Repeat("é", 300) + ".mp4"); len(got) > maxBytes || !strings.HasSuffix(got, "é.mp4") || !utf8.ValidString(got) {
		t.Errorf("a long name became %q", got)
	}
}

func TestSafeFolders(t *testing.T) {
	for folders, want := range map[string]string{
		"Course/Week 1":       "Course/Week 1",
		"../../Windows":       "Windows",
		`C:\Windows/..`:       "C__Windows",
		"/a//b/":              "a/b",
		"a/. ./NUL/b.":        "a/_NUL/b",
		"":                    "",
		"a/\u202e/what?/x \n": "a/what_/x",
	} {
		if got := SafeFolders(folders); got != want {
			t.Errorf("%q became %q, want %q", folders, got, want)
		}
	}
	if got := SafeFolder(strings.Repeat("a", maxFolderBytes-1) + " b"); got != strings.Repeat("a", maxFolderBytes-1) {
		t.Errorf("a long name became %q", got)
	}
	if got := SafeFolders(strings.Repeat("a/", 100)); strings.Count(got, "a") != maxFolders {
		t.Errorf("%q", got)
	}
}
