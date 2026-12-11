// Package releasever keeps the application version consistent across the build files. build/config.yml is the
// single source; Apply writes a version into every file that repeats it (Windows version resources, the application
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

// InstallerName is the release installer's file name for a version.
func InstallerName(version string) string {
	return fmt.Sprintf("GoDownloader-%s-beta-windows-amd64-setup.exe", version)
}

var plainVersion = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)

// Numeric is the four-part Windows version ("0.9.2" -> "0.9.2.0").
func Numeric(version string) string { return version + ".0" }

// rule rewrites one kind of version occurrence in one file. pattern has exactly one capture group: the old version.
type rule struct {
	file    string
	pattern *regexp.Regexp
	value   func(version string) string
	count   int // occurrences expected
}

func q(s string) string { return regexp.QuoteMeta(s) }

var rules = []rule{
	{"build/config.yml", regexp.MustCompile(`(?m)^  version: "([^"]+)"`), plain, 1},
	{"build/windows/info.json", regexp.MustCompile(`"ProductVersion": "([^"]+)"`), plain, 2},
	{"build/windows/info.json", regexp.MustCompile(`"FileVersion": "([^"]+)"`), plain, 2},
	{"build/windows/info.json", regexp.MustCompile(`"file_version": "([^"]+)"`), Numeric, 1},
	{"build/windows/info.json", regexp.MustCompile(`"product_version": "([^"]+)"`), Numeric, 1},
	{"build/windows/wails.exe.manifest", regexp.MustCompile(q(`name="com.godownloader.desktop.app" version="`) + `([^"]+)"`), Numeric, 1},
	{"build/windows/installer.nsi", regexp.MustCompile(`GoDownloader-([0-9.]+)-beta-windows-amd64-setup\.exe`), plain, 1},
	{"build/windows/installer.nsi", regexp.MustCompile(`VIProductVersion "([^"]+)"`), Numeric, 1},
	{"build/windows/installer.nsi", regexp.MustCompile(`VIAddVersionKey "ProductVersion" "([^"]+)"`), plain, 1},
	{"build/windows/installer.nsi", regexp.MustCompile(`VIAddVersionKey "FileVersion" "([^"]+)"`), Numeric, 1},
	{"build/windows/installer.nsi", regexp.MustCompile(`"DisplayVersion" "([^"]+)"`), plain, 1},
	{"build/windows/Taskfile.yml", regexp.MustCompile(`buildinfo\.Version=([0-9.]+)`), plain, 1},
	{"build/windows/Taskfile.yml", regexp.MustCompile(`GoDownloader-([0-9.]+)-beta-windows-amd64`), plain, 3},
	{"build/windows/Taskfile.yml", regexp.MustCompile(`write-build-manifest\.ps1 -Version ([0-9.]+)`), plain, 1},
	{"build/windows/package-installer.ps1", regexp.MustCompile(`\$InstallerName = 'GoDownloader-([0-9.]+)-beta-windows-amd64-setup\.exe'`), plain, 1},
}

func plain(v string) string { return v }

// Validate accepts MAJOR.MINOR.PATCH (Windows version resources need plain numbers).
func Validate(version string) error {
	if !plainVersion.MatchString(version) {
		return fmt.Errorf("version %q must be MAJOR.MINOR.PATCH, e.g. 0.9.2", version)
	}
	return nil
}

// Current reads the version from build/config.yml.
func Current(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, "build", "config.yml"))
	if err != nil {
		return "", err
	}
	m := rules[0].pattern.FindStringSubmatch(string(data))
	if m == nil {
		return "", errors.New("build/config.yml has no version")
	}
	return m[1], nil
}

// Check reports every occurrence that does not match build/config.yml's version.
func Check(root string) (string, []string, error) {
	version, err := Current(root)
	if err != nil {
		return "", nil, err
	}
	var problems []string
	for _, r := range rules {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(r.file)))
		if err != nil {
			return "", nil, err
		}
		matches := r.pattern.FindAllStringSubmatch(string(data), -1)
		if len(matches) != r.count {
			problems = append(problems, fmt.Sprintf("%s: expected %d occurrence(s) of %s, found %d", r.file, r.count, r.pattern, len(matches)))
			continue
		}
		for _, m := range matches {
			if want := r.value(version); m[1] != want {
				problems = append(problems, fmt.Sprintf("%s: %q should be %q", r.file, m[0], strings.Replace(m[0], m[1], want, 1)))
			}
		}
	}
	return version, problems, nil
}

// Apply writes version into every build file and returns the files it changed.
func Apply(root, version string) ([]string, error) {
	if err := Validate(version); err != nil {
		return nil, err
	}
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
		want := r.value(version)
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
