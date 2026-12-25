package releasever

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const repoRoot = "../.."

func copyBuildFiles(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	for _, r := range rules {
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(r.file)))
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dst, filepath.FromSlash(r.file))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

// The repository's build files agree with build/config.yml.
func TestRepositoryVersionIsConsistent(t *testing.T) {
	r, problems, err := Check(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(r.Version); err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

func TestApplyChangesEveryFile(t *testing.T) {
	root := copyBuildFiles(t)
	changed, err := Apply(root, "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 6 {
		t.Fatalf("changed %v", changed)
	}
	v, problems, err := Check(root)
	if err != nil || v.Version != "1.2.3" || len(problems) != 0 {
		t.Fatalf("after apply: %s %v %v", v, problems, err)
	}
	nsi, _ := os.ReadFile(filepath.Join(root, "build", "windows", "installer.nsi"))
	for _, want := range []string{v.InstallerName(), `!define APP_VERSION "1.2.3"`} {
		if !strings.Contains(string(nsi), want) {
			t.Errorf("installer.nsi lacks %q", want)
		}
	}
	// The channel comes from build/config.yml: a stable build has other file names and carries its channel.
	config := filepath.Join(root, "build", "config.yml")
	data, _ := os.ReadFile(config)
	stable := strings.Replace(string(data), `channel: "beta"`, `channel: "stable"`, 1)
	if err := os.WriteFile(config, []byte(stable), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, problems, _ := Check(root); len(problems) == 0 {
		t.Fatal("a channel that only build/config.yml knows must be reported")
	}
	if _, err := Apply(root, "1.2.3"); err != nil {
		t.Fatal(err)
	}
	task, _ := os.ReadFile(filepath.Join(root, "build", "windows", "Taskfile.yml"))
	if !strings.Contains(string(task), "buildinfo.Channel=stable") || strings.Contains(string(task), "-beta") ||
		!strings.Contains(string(task), "GoDownloader-1.2.3-windows-amd64-setup.exe") {
		t.Fatal("the Windows build task still builds a beta")
	}
	if again, _ := Apply(root, "1.2.3"); len(again) != 0 {
		t.Fatalf("applying the same version changed %v", again)
	}
}

func TestCheckFindsDisagreementAndApplyRefusesBadInput(t *testing.T) {
	root := copyBuildFiles(t)
	p := filepath.Join(root, "build", "windows", "installer.nsi")
	data, _ := os.ReadFile(p)
	cur, _ := Current(root)
	_ = os.WriteFile(p, []byte(strings.Replace(string(data), `APP_VERSION "`+cur.Version+`"`, `APP_VERSION "9.9.9"`, 1)), 0o644)
	if _, problems, _ := Check(root); len(problems) != 1 || !strings.Contains(problems[0], "APP_VERSION") {
		t.Fatalf("problems %v", problems)
	}
	for _, bad := range []string{"0.9", "v0.9.2", "0.9.2-beta", ""} {
		if _, err := Apply(root, bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	_ = os.WriteFile(filepath.Join(root, "build", "windows", "wails.exe.manifest"), []byte("no version here"), 0o644)
	if _, err := Apply(root, "2.0.0"); err == nil {
		t.Fatal("a file without the expected occurrence must stop Apply")
	}
	if Numeric("0.9.2") != "0.9.2.0" || (Release{"0.9.2", "beta"}).InstallerName() != "GoDownloader-0.9.2-beta-windows-amd64-setup.exe" ||
		(Release{"1.0.0", "stable"}).BuildManifestName() != "GoDownloader-1.0.0-windows-amd64-build-manifest.json" {
		t.Fatal("names")
	}
	if _, err := Current(t.TempDir()); err == nil {
		t.Fatal("missing config accepted")
	}
}
