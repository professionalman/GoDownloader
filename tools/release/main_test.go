package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"downloader/internal/releasever"
	"downloader/internal/updater"
)

const head = "0123456789abcdef0123456789abcdef01234567"

func buildManifest(sha string) map[string]any {
	return map[string]any{
		"schema":           "godownloader.build-manifest/v2",
		"version":          "1.2.0",
		"releaseCandidate": true,
		"source": map[string]any{
			"repositoryHead":    head,
			"embeddedBuildInfo": map[string]any{"version": "1.2.0", "channel": "stable", "releaseUpdates": true},
		},
		"artifacts": []any{
			map[string]any{"fileName": "GoDownloader.exe", "sha256": strings.Repeat("0", 64)},
			map[string]any{"fileName": "GoDownloader-1.2.0-windows-amd64-setup.exe", "sha256": sha},
		},
	}
}

func TestOnlyTheCleanBuildOfTheCurrentCommitIsSigned(t *testing.T) {
	release := releasever.Release{Version: "1.2.0", Channel: "stable"}
	dir := t.TempDir()
	installer := filepath.Join(dir, release.InstallerName())
	if err := os.WriteFile(installer, []byte("installer"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := fileSHA256(installer)
	if err != nil {
		t.Fatal(err)
	}
	source := func(m map[string]any) map[string]any { return m["source"].(map[string]any) }
	embedded := func(m map[string]any) map[string]any { return source(m)["embeddedBuildInfo"].(map[string]any) }
	for name, tc := range map[string]struct {
		change func(m map[string]any)
		want   string // part of the refusal; "" = accepted
	}{
		"clean build":       {func(map[string]any) {}, ""},
		"other format":      {func(m map[string]any) { m["schema"] = "godownloader.build-manifest/v1" }, "unknown format"},
		"other version":     {func(m map[string]any) { m["version"] = "1.1.0" }, "for version 1.1.0"},
		"uncommitted":       {func(m map[string]any) { m["releaseCandidate"] = false }, "not committed"},
		"other commit":      {func(m map[string]any) { source(m)["repositoryHead"] = strings.Repeat("f", 40) }, "built from commit ffff"},
		"program version":   {func(m map[string]any) { embedded(m)["version"] = "(devel)" }, "says that it is version (devel)"},
		"program channel":   {func(m map[string]any) { delete(embedded(m), "channel") }, `channel is "", not "stable"`},
		"test updates":      {func(m map[string]any) { embedded(m)["releaseUpdates"] = false }, "test build"},
		"installer differs": {func(m map[string]any) { m["artifacts"].([]any)[1].(map[string]any)["sha256"] = strings.Repeat("a", 64) }, "SHA-256 differs"},
		"installer missing": {func(m map[string]any) { m["artifacts"] = m["artifacts"].([]any)[:1] }, "does not mention"},
	} {
		t.Run(name, func(t *testing.T) {
			m := buildManifest(sha)
			tc.change(m)
			data, _ := json.Marshal(m)
			path := filepath.Join(t.TempDir(), "manifest.json")
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
			err := checkBuild(installer, path, release, head)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
		})
	}
	if err := checkBuild(installer, filepath.Join(dir, "missing.json"), release, head); err == nil {
		t.Fatal("an installer without a build manifest was accepted")
	}
}

// The package command stops before it reads the key when the installer has no build manifest.
func TestPackageNeedsABuildManifest(t *testing.T) {
	t.Chdir("../..")
	release, err := releasever.Current(".")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	installer := filepath.Join(dir, release.InstallerName())
	if err := os.WriteFile(installer, []byte("installer"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	err = pkg([]string{"-installer", installer, "-key", filepath.Join(dir, "no.key"), "-out", out})
	if err == nil || !strings.Contains(err.Error(), "build manifest cannot be read") {
		t.Fatalf("error %v", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("the output folder was created")
	}
}

// A release gets its component list. The key of this test is not built into the program, so the command ends with an error
// after everything is written.
func TestPackageWritesTheComponentList(t *testing.T) {
	t.Chdir("../..")
	if _, err := os.Stat("web/node_modules"); err != nil {
		t.Skip("web/node_modules not installed")
	}
	release, err := releasever.Current(".")
	if err != nil {
		t.Fatal(err)
	}
	commit, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Skip("not a git checkout")
	}
	dir := t.TempDir()
	if err := genkey([]string{"-out", dir}); err != nil {
		t.Fatal(err)
	}
	installer := filepath.Join(dir, release.InstallerName())
	if err := os.WriteFile(installer, []byte("installer"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := fileSHA256(installer)
	if err != nil {
		t.Fatal(err)
	}
	m := buildManifest(sha)
	m["version"] = release.Version
	m["source"] = map[string]any{"repositoryHead": strings.TrimSpace(string(commit)),
		"embeddedBuildInfo": map[string]any{"version": release.Version, "channel": release.Channel, "releaseUpdates": true}}
	m["artifacts"] = []any{map[string]any{"fileName": release.InstallerName(), "sha256": sha}}
	data, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, release.BuildManifestName()), data, 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	err = pkg([]string{"-installer", installer, "-key", filepath.Join(dir, "update-signing.key"), "-out", out})
	if err == nil || !strings.Contains(err.Error(), "does not verify with a key built into") {
		t.Fatalf("error %v", err)
	}
	var list struct {
		BOMFormat string `json:"bomFormat"`
		Metadata  struct {
			Component struct{ Version string }
		}
	}
	data, err = os.ReadFile(filepath.Join(out, release.SBOMName()))
	if err != nil || json.Unmarshal(data, &list) != nil || list.BOMFormat != "CycloneDX" || list.Metadata.Component.Version != release.Version {
		t.Fatalf("component list %+v, %v", list, err)
	}
}

func TestSignedManifestNamesItsChannel(t *testing.T) {
	dir := t.TempDir()
	if err := genkey([]string{"-out", dir}); err != nil {
		t.Fatal(err)
	}
	installer := filepath.Join(dir, "GoDownloader-1.2.0-windows-amd64-setup.exe")
	if err := os.WriteFile(installer, []byte("installer"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, updater.ManifestAsset)
	if err := manifest([]string{"-version", "1.2.0", "-channel", "stable", "-installer", installer, "-out", path}); err != nil {
		t.Fatal(err)
	}
	if err := sign([]string{"-key", filepath.Join(dir, "update-signing.key"), "-in", path}); err != nil {
		t.Fatal(err)
	}
	encoded, _ := os.ReadFile(filepath.Join(dir, "update-signing.pub"))
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encoded)))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	sig, _ := os.ReadFile(path + ".sig")
	m, err := updater.VerifyManifest(data, sig, []ed25519.PublicKey{pub})
	if err != nil || m.Channel != updater.ChannelStable || m.Version != "1.2.0" {
		t.Fatalf("%+v %v", m, err)
	}
	if err := manifest([]string{"-version", "1.2.0", "-channel", "nightly", "-installer", installer, "-out", path}); err == nil {
		t.Fatal("an unknown channel was accepted")
	}
}
