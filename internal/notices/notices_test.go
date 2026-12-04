package notices

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const repoRoot = "../.."

// The committed notices must match what the current dependencies produce. Regenerate with `go run ./tools/notices`.
func TestNoticesAreUpToDate(t *testing.T) {
	if _, err := os.Stat(filepath.Join(repoRoot, "web", "node_modules")); err != nil {
		t.Skip("web/node_modules not installed")
	}
	want, err := Generate(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"THIRD_PARTY_NOTICES.md", filepath.Join("web", "src", "generated", "third-party-notices.md")} {
		got, err := os.ReadFile(filepath.Join(repoRoot, f))
		if err != nil {
			t.Fatalf("%s: %v (run: go run ./tools/notices)", f, err)
		}
		if strings.ReplaceAll(string(got), "\r\n", "\n") != want {
			t.Errorf("%s is out of date; run: go run ./tools/notices", f)
		}
	}
}

// Every web/package.json dependency is either bundled (and therefore listed) or explicitly build-only.
func TestEveryWebDependencyIsClassified(t *testing.T) {
	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	data, err := os.ReadFile(filepath.Join(repoRoot, "web", "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		t.Fatal(err)
	}
	notices, err := os.ReadFile(filepath.Join(repoRoot, "THIRD_PARTY_NOTICES.md"))
	if err != nil {
		t.Fatal(err)
	}
	for name := range pkg.Dependencies {
		if BuildOnlyPackages[name] {
			continue
		}
		if !strings.Contains(string(notices), "### "+name+" ") {
			t.Errorf("web dependency %s is neither in the notices nor marked build-only", name)
		}
	}
}

func TestIdentifyAndRender(t *testing.T) {
	for text, want := range map[string]string{
		"Apache License\nVersion 2.0, January 2004":                                "Apache-2.0",
		"Mozilla Public License Version 2.0":                                       "MPL-2.0",
		"Permission is hereby granted, free of charge, to any person":              "MIT",
		"Permission to use, copy, modify, and/or distribute this software":         "ISC",
		"Redistribution and use in source and binary forms... Neither the name of": "BSD-3-Clause",
		"Redistribution and use in source and binary forms, with or without":       "BSD-2-Clause",
		"custom terms": "see licence text",
	} {
		if got := identify([]string{text}); got != want {
			t.Errorf("identify(%q) = %q, want %q", text, got, want)
		}
	}
	out := Render(Component{Name: "Go", License: "BSD-3-Clause", Texts: []string{"go text\n"}},
		[]Component{{Name: "example.com/m", Version: "v1", License: "MIT", Texts: []string{"mit text\n"}}},
		[]Component{{Name: "react", Version: "19", License: "MIT", Texts: []string{"react text\n"}}})
	for _, s := range []string{"| example.com/m | v1 | MIT |", "### react 19", "mit text", "yt-dlp", "GNU General\n  Public License version 3 or later"} {
		if !strings.Contains(out, s) {
			t.Errorf("rendered notices miss %q", s)
		}
	}
	if _, err := licenseTexts(t.TempDir()); err == nil {
		t.Error("a directory without a licence file must be an error")
	}
}
