// Package notices builds THIRD_PARTY_NOTICES.md: the licence texts of every third-party component shipped inside
// GoDownloader (Go modules linked into the binaries, the Go runtime, and the JavaScript packages bundled into the UI)
// plus a statement about components GoDownloader uses but does not ship. Regenerate with `go run ./tools/notices`.
package notices

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Component is one third-party component and its licence texts.
type Component struct {
	Name    string
	Version string
	License string
	Texts   []string // contents of LICENSE / COPYING / NOTICE files
}

// BuildOnlyPackages are web/package.json dependencies used only while building the UI; nothing of them is shipped.
var BuildOnlyPackages = map[string]bool{
	"@tailwindcss/vite": true,
}

// LicenseFromGoModule names npm packages that ship without a licence file but belong to a project whose Go module
// (linked into GoDownloader) carries the project's licence text.
var LicenseFromGoModule = map[string]string{
	"@wailsio/runtime": "github.com/wailsapp/wails/v3",
}

// MainPackages are the binaries whose linked modules are shipped.
var MainPackages = []string{"./cmd/desktop", "./cmd/server"}

var licenseFile = regexp.MustCompile(`(?i)^(licen[cs]e|copying|notice|unlicense)(\.(md|txt|rst))?$`)

// GoModules returns the third-party Go modules linked into the shipped binaries.
func GoModules(repoRoot string) ([]Component, error) {
	return linkedModules(repoRoot, nil, MainPackages...)
}

// linkedModules returns the third-party modules that a build with the arguments and additional environment links.
func linkedModules(repoRoot string, env []string, buildArgs ...string) ([]Component, error) {
	cmd := exec.Command("go", append([]string{"list", "-deps", "-json"}, buildArgs...)...)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	type mod struct {
		Path, Version, Dir string
		Main               bool
		Replace            *struct{ Path string }
	}
	seen := map[string]mod{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p struct {
			Standard bool
			Module   *mod
		}
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode go list: %w", err)
		}
		if p.Standard || p.Module == nil || p.Module.Main {
			continue
		}
		if r := p.Module.Replace; r != nil && strings.HasPrefix(r.Path, "./") {
			continue // part of this repository, see third_party
		}
		seen[p.Module.Path] = *p.Module
	}
	var comps []Component
	for _, m := range seen {
		texts, err := licenseTexts(m.Dir)
		if err != nil {
			return nil, fmt.Errorf("module %s: %w", m.Path, err)
		}
		comps = append(comps, Component{Name: m.Path, Version: m.Version, License: identify(texts), Texts: texts})
	}
	sortComponents(comps)
	return comps, nil
}

// GoRuntime is the Go standard library and runtime, statically linked into every binary.
func GoRuntime(repoRoot string) (Component, error) {
	cmd := exec.Command("go", "env", "GOROOT", "GOVERSION")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return Component{}, fmt.Errorf("go env: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n")
	if len(lines) < 2 {
		return Component{}, errors.New("go env: unexpected output")
	}
	text, err := os.ReadFile(filepath.Join(strings.TrimSpace(lines[0]), "LICENSE"))
	if err != nil {
		return Component{}, err
	}
	// The toolchain version differs between machines; the licence text does not.
	return Component{Name: "The Go programming language (standard library and runtime)", Version: "", License: "BSD-3-Clause", Texts: []string{normalize(string(text))}}, nil
}

// NpmPackages returns the JavaScript packages bundled into the UI: web/package.json runtime dependencies and their
// own dependencies. Every web/package.json dependency must be either bundled or listed in BuildOnlyPackages.
func NpmPackages(webDir string) ([]Component, error) {
	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := readJSON(filepath.Join(webDir, "package.json"), &pkg); err != nil {
		return nil, err
	}
	queue := []string{}
	for name := range pkg.Dependencies {
		if !BuildOnlyPackages[name] {
			queue = append(queue, name)
		}
	}
	seen := map[string]bool{}
	var comps []Component
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		dir := filepath.Join(webDir, "node_modules", filepath.FromSlash(name))
		var meta struct {
			Version      string            `json:"version"`
			License      any               `json:"license"`
			Dependencies map[string]string `json:"dependencies"`
		}
		if err := readJSON(filepath.Join(dir, "package.json"), &meta); err != nil {
			return nil, fmt.Errorf("npm package %s: %w (run npm install in web/)", name, err)
		}
		texts, err := licenseTexts(dir)
		if err != nil && LicenseFromGoModule[name] == "" {
			return nil, fmt.Errorf("npm package %s: %w", name, err)
		}
		license := fmt.Sprint(meta.License)
		if m, ok := meta.License.(map[string]any); ok {
			license = fmt.Sprint(m["type"])
		}
		comps = append(comps, Component{Name: name, Version: meta.Version, License: license, Texts: texts})
		for dep := range meta.Dependencies {
			queue = append(queue, dep)
		}
	}
	sortComponents(comps)
	return comps, nil
}

// NotShipped describes components GoDownloader uses or downloads but does not ship.
const NotShipped = `## Components GoDownloader uses but does not ship

These programs are not included in GoDownloader. They are separate programs with their own licences. GoDownloader
starts them or talks to them; it does not modify them.

- **yt-dlp**: downloaded only when you choose *Install* or *Update* in Settings → Dependencies, from the official
  releases at https://github.com/yt-dlp/yt-dlp/releases, and verified against the yt-dlp release signature. The
  yt-dlp source code is released under the Unlicense. The Windows program yt-dlp.exe is built with PyInstaller and
  includes components under other licences, which makes the program as a whole available under the **GNU General
  Public License version 3 or later**. Its source code is available at https://github.com/yt-dlp/yt-dlp.
- **aria2** (GNU GPL version 2 or later): optional, installed and run by you; GoDownloader sends it requests over
  its RPC interface.
- **qBittorrent** (GNU GPL version 2 or later): optional for torrents, installed and run by you;
  GoDownloader uses its Web API.
- **FFmpeg / FFprobe**: either provided by you, or downloaded only when you choose *Install* in Settings →
  Dependencies, from the Windows builds published at https://github.com/FFmpeg-Builds/FFmpeg-Builds, and checked
  against that release's published SHA-256. Those "gpl" builds are distributed under the **GNU General Public
  License** because they include GPL-only components such as libx264 (FFmpeg itself is LGPL 2.1 or later). Source
  code: https://ffmpeg.org and the build scripts at https://github.com/FFmpeg-Builds/FFmpeg-Builds. yt-dlp runs it to
  merge and convert media.
- **Deno** (MIT licence): either provided by you, or downloaded only when you choose *Install* in Settings →
  Dependencies, from the official releases at https://github.com/denoland/deno/releases, and checked against the
  release's published SHA-256. yt-dlp uses it for sites that require JavaScript.
`

// Render produces the notices document.
func Render(goRuntime Component, goMods, npm []Component) string {
	var b strings.Builder
	b.WriteString("# Third-party software notices\n\n")
	b.WriteString("GoDownloader includes the third-party software listed below. Each component is used under the licence shown, whose\n")
	b.WriteString("full text follows. This file is generated by `go run ./tools/notices`; do not edit it by hand.\n\n")
	b.WriteString("## Summary\n\n| Component | Version | Licence |\n|---|---|---|\n")
	all := append([]Component{goRuntime}, append(append([]Component{}, goMods...), npm...)...)
	for _, c := range all {
		fmt.Fprintf(&b, "| %s | %s | %s |\n", c.Name, c.Version, c.License)
	}
	b.WriteString("\n")
	var mpl []string
	for _, c := range all {
		if c.License == "MPL-2.0" && strings.Contains(c.Name, ".") && !strings.Contains(c.Name, " ") {
			mpl = append(mpl, fmt.Sprintf("- %s %s: source code is available at https://%s", c.Name, c.Version, c.Name))
		}
	}
	if len(mpl) > 0 {
		b.WriteString("Components under the Mozilla Public License 2.0 are used unmodified. Their source code is available here:\n\n")
		b.WriteString(strings.Join(mpl, "\n"))
		b.WriteString("\n\n")
	}
	b.WriteString("github.com/mattn/go-sqlite3 includes the SQLite library, which its authors have dedicated to the public domain\n(https://www.sqlite.org/copyright.html).\n\n")
	b.WriteString(NotShipped)
	section := func(title string, comps []Component) {
		fmt.Fprintf(&b, "\n## %s\n", title)
		for _, c := range comps {
			fmt.Fprintf(&b, "\n### %s", c.Name)
			if c.Version != "" {
				fmt.Fprintf(&b, " %s", c.Version)
			}
			fmt.Fprintf(&b, "\n\nLicence: %s\n", c.License)
			for _, t := range c.Texts {
				b.WriteString("\n```text\n")
				b.WriteString(strings.TrimRight(t, "\n"))
				b.WriteString("\n```\n")
			}
		}
	}
	section("Go runtime", []Component{goRuntime})
	section("Go modules linked into GoDownloader", goMods)
	section("JavaScript packages bundled into the user interface", npm)
	return b.String()
}

// Generate builds the notices document for the repository at repoRoot.
func Generate(repoRoot string) (string, error) {
	rt, err := GoRuntime(repoRoot)
	if err != nil {
		return "", err
	}
	mods, err := GoModules(repoRoot)
	if err != nil {
		return "", err
	}
	npm, err := NpmPackages(filepath.Join(repoRoot, "web"))
	if err != nil {
		return "", err
	}
	for i := range npm {
		if len(npm[i].Texts) > 0 {
			continue
		}
		modPath := LicenseFromGoModule[npm[i].Name]
		for _, m := range mods {
			if m.Name == modPath {
				npm[i].Texts = append([]string{fmt.Sprintf("(The %s package has no licence file of its own; it is part of the %s project, whose licence follows.)\n", npm[i].Name, modPath)}, m.Texts...)
			}
		}
		if len(npm[i].Texts) == 0 {
			return "", fmt.Errorf("npm package %s: no licence text found", npm[i].Name)
		}
	}
	return Render(rt, mods, npm), nil
}

func licenseTexts(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && licenseFile.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, errors.New("no licence file found")
	}
	texts := make([]string, 0, len(names))
	for _, n := range names {
		data, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			return nil, err
		}
		texts = append(texts, normalize(string(data)))
	}
	return texts, nil
}

func normalize(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSpace(s) + "\n"
}

// identify names the licence of the given texts (best effort, for the summary table only).
func identify(texts []string) string {
	t := strings.ToLower(strings.Join(texts, "\n"))
	switch {
	case strings.Contains(t, "apache license") && strings.Contains(t, "version 2.0"):
		return "Apache-2.0"
	case strings.Contains(t, "mozilla public license") && strings.Contains(t, "2.0"):
		return "MPL-2.0"
	case strings.Contains(t, "permission is hereby granted, free of charge"):
		return "MIT"
	case strings.Contains(t, "permission to use, copy, modify, and/or distribute") || strings.Contains(t, "permission to use, copy, modify, and distribute"):
		return "ISC"
	case strings.Contains(t, "neither the name") || strings.Contains(t, "names of its contributors"):
		return "BSD-3-Clause"
	case strings.Contains(t, "redistribution and use in source and binary forms"):
		return "BSD-2-Clause"
	}
	return "see licence text"
}

func sortComponents(c []Component) {
	sort.Slice(c, func(i, j int) bool { return c[i].Name < c[j].Name })
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
