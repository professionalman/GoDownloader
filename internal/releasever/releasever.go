// Package releasever keeps the version and the release channel consistent across the build files. build/config.yml is
// the single source; Apply writes them into every file that repeats them (Windows version resources, the application
// manifest, the NSIS installer script and the Windows build task) and Check reports any file that disagrees.
package releasever

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Release is what build/config.yml says about the next build.
type Release struct {
	Version string // MAJOR.MINOR.PATCH
	Channel string // "stable" or "beta"
}

// label is the version as it appears in file names. Only a beta names its channel there.
func (r Release) label() string {
	if r.Channel == "beta" {
		return r.Version + "-beta"
	}
	return r.Version
}

// InstallerName is the file name of the installer.
func (r Release) InstallerName() string {
	return fmt.Sprintf("GoDownloader-%s-windows-amd64-setup.exe", r.label())
}

// BuildManifestName is the file name of the record that write-build-manifest.ps1 makes of the build.
func (r Release) BuildManifestName() string {
	return fmt.Sprintf("GoDownloader-%s-windows-amd64-build-manifest.json", r.label())
}

// SBOMName is the file name of the component list of the release.
func (r Release) SBOMName() string {
	return fmt.Sprintf("GoDownloader-%s-windows-amd64-sbom.cdx.json", r.label())
}

var plainVersion = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)

// Numeric is the four-part Windows version ("0.9.2" -> "0.9.2.0").
func Numeric(version string) string { return version + ".0" }

// rule rewrites one kind of occurrence in one file. pattern has exactly one capture group: the old value.
type rule struct {
	file    string
	pattern *regexp.Regexp
	value   func(Release) string
	count   int // occurrences expected
}

func q(s string) string { return regexp.QuoteMeta(s) }

var rules = []rule{
	{"build/config.yml", regexp.MustCompile(`(?m)^  version: "([^"]+)"`), plain, 1},
	{"build/windows/info.json", regexp.MustCompile(`"ProductVersion": "([^"]+)"`), plain, 2},
	{"build/windows/info.json", regexp.MustCompile(`"FileVersion": "([^"]+)"`), plain, 2},
	{"build/windows/info.json", regexp.MustCompile(`"file_version": "([^"]+)"`), numeric, 1},
	{"build/windows/info.json", regexp.MustCompile(`"product_version": "([^"]+)"`), numeric, 1},
	{"build/windows/wails.exe.manifest", regexp.MustCompile(q(`name="com.godownloader.desktop.app" version="`) + `([^"]+)"`), numeric, 1},
	{"build/windows/installer.nsi", regexp.MustCompile(`GoDownloader-([0-9.]+(?:-beta)?)-windows-amd64-setup\.exe`), Release.label, 1},
	{"build/windows/installer.nsi", regexp.MustCompile(`!define APP_VERSION "([^"]+)"`), plain, 1},
	{"build/windows/Taskfile.yml", regexp.MustCompile(`buildinfo\.Version=([0-9.]+)`), plain, 1},
	{"build/windows/Taskfile.yml", regexp.MustCompile(`GoDownloader-([0-9.]+(?:-beta)?)-windows-amd64`), Release.label, 3},
	{"build/windows/Taskfile.yml", regexp.MustCompile(`buildinfo\.Channel=([a-z]+)`), channel, 1},
	{"build/windows/Taskfile.yml", regexp.MustCompile(`write-build-manifest\.ps1 -Version ([0-9.]+)`), plain, 1},
	{"build/windows/package-installer.ps1", regexp.MustCompile(`\$InstallerName = 'GoDownloader-([0-9.]+(?:-beta)?)-windows-amd64-setup\.exe'`), Release.label, 1},
}

func plain(r Release) string   { return r.Version }
func numeric(r Release) string { return Numeric(r.Version) }
func channel(r Release) string { return r.Channel }

var channelPattern = regexp.MustCompile(`(?m)^  channel: "(stable|beta)"`)

// Validate accepts MAJOR.MINOR.PATCH (Windows version resources need plain numbers).
func Validate(version string) error {
	if !plainVersion.MatchString(version) {
		return fmt.Errorf("version %q must be MAJOR.MINOR.PATCH, e.g. 0.9.2", version)
	}
	return nil
}

// Current reads the version and the channel from build/config.yml.
func Current(root string) (Release, error) {
	data, err := os.ReadFile(filepath.Join(root, "build", "config.yml"))
	if err != nil {
		return Release{}, err
	}
	version := rules[0].pattern.FindStringSubmatch(string(data))
	if version == nil {
		return Release{}, errors.New("build/config.yml has no version")
	}
	channel := channelPattern.FindStringSubmatch(string(data))
	if channel == nil {
		return Release{}, errors.New(`build/config.yml has no channel: it must say channel: "stable" or channel: "beta"`)
	}
	return Release{Version: version[1], Channel: channel[1]}, nil
}

// Check reports every occurrence that does not match build/config.yml.
func Check(root string) (Release, []string, error) {
	release, err := Current(root)
	if err != nil {
		return Release{}, nil, err
	}
	var problems []string
	for _, r := range rules {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(r.file)))
		if err != nil {
			return Release{}, nil, err
		}
		matches := r.pattern.FindAllStringSubmatch(string(data), -1)
		if len(matches) != r.count {
			problems = append(problems, fmt.Sprintf("%s: expected %d occurrence(s) of %s, found %d", r.file, r.count, r.pattern, len(matches)))
			continue
		}
		for _, m := range matches {
			if want := r.value(release); m[1] != want {
				problems = append(problems, fmt.Sprintf("%s: %q should be %q", r.file, m[0], strings.Replace(m[0], m[1], want, 1)))
			}
		}
	}
	return release, problems, nil
}

// Apply writes version, and the channel that build/config.yml names, into every build file and returns the files it
// changed.
func Apply(root, version string) ([]string, error) {
	if err := Validate(version); err != nil {
		return nil, err
	}
	release, err := Current(root)
	if err != nil {
		return nil, err
	}
	release.Version = version
	contents := map[string]string{}
	for _, r := range rules {
		if _, ok := contents[r.file]; !ok {
			data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(r.file)))
			if err != nil {
				return nil, err
			}
			contents[r.file] = string(data)
		}
		text := contents[r.file]
		if n := len(r.pattern.FindAllStringIndex(text, -1)); n != r.count {
			return nil, fmt.Errorf("%s: expected %d occurrence(s) of %s, found %d; not changing anything", r.file, r.count, r.pattern, n)
		}
		want := r.value(release)
		contents[r.file] = r.pattern.ReplaceAllStringFunc(text, func(m string) string {
			sub := r.pattern.FindStringSubmatchIndex(m)
			return m[:sub[2]] + want + m[sub[3]:]
		})
	}
	var changed []string
	for file, text := range contents {
		path := filepath.Join(root, filepath.FromSlash(file))
		old, err := os.ReadFile(path)
		if err != nil {
			return changed, err
		}
		if string(old) == text {
			continue
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			return changed, err
		}
		changed = append(changed, file)
	}
	return changed, nil
}
