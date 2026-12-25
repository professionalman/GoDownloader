package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"downloader/internal/buildinfo"
	"downloader/internal/updater"
)

func TestInstalledCopyProblem(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Programs", "GoDownloader")
	if r := installedCopyProblem(filepath.Join(dir, "GoDownloader.exe"), dir); r != "" {
		t.Fatalf("installed copy refused: %s", r)
	}
	if r := installedCopyProblem(filepath.Join(dir, "godownloader.EXE"), dir); r != "" {
		t.Fatalf("case differences must not matter on Windows: %s", r)
	}
	for _, self := range []string{filepath.Join(t.TempDir(), "GoDownloader.exe"), filepath.Join(dir, "sub", "GoDownloader.exe"), filepath.Join(dir, "other.exe")} {
		if installedCopyProblem(self, dir) == "" {
			t.Errorf("%s accepted as the installed copy", self)
		}
	}
	if installedCopyProblem(filepath.Join(dir, "GoDownloader.exe"), "") == "" {
		t.Error("no installation must mean no updates")
	}
}

func TestUpdateServiceForDevelopmentBuild(t *testing.T) {
	root := t.TempDir()
	s := &DesktopService{}
	if st := s.GetUpdateStatus(); st.State != updater.StateUnsupported {
		t.Fatalf("%+v", st)
	}
	if st := s.CheckForUpdate(); st.State != updater.StateUnsupported {
		t.Fatalf("%+v", st)
	}
	if st := s.DownloadUpdate(); st.State != updater.StateUnsupported {
		t.Fatalf("%+v", st)
	}
	if err := s.InstallUpdate(); err == nil {
		t.Fatal("install without updates accepted")
	}
	s.updates = newUpdateService(root, filepath.Join(root, "d.db"), func() {})
	if st := s.GetUpdateStatus(); st.State != updater.StateUnsupported || st.Reason == "" {
		t.Fatalf("a test binary (development version, not installed) must not offer updates: %+v", st)
	}
	if runUpdateHelper(filepath.Join(root, "no-plan.json")) != 1 {
		t.Fatal("helper without a plan must fail")
	}
}

func TestTriggeredUpdateWithoutUpdatesDoesNothing(t *testing.T) {
	(&DesktopService{}).runTriggeredUpdate() // unsupported: returns after the check
}

// An update waits for the health report of the new version. It must come from the page, not from the start of the core:
// a version whose window stays empty has to be rolled back.
func TestPageReportsHealthToAWaitingUpdate(t *testing.T) {
	orig := buildinfo.Version
	t.Cleanup(func() { buildinfo.Version = orig })
	buildinfo.Version = "0.9.9"

	root := t.TempDir()
	plan := filepath.Join(root, "updates", "plan.json")
	if err := os.MkdirAll(filepath.Dir(plan), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan, []byte(`{"toVersion":"0.9.9"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &DesktopService{dataRoot: root}
	s.updates = newUpdateService(root, filepath.Join(root, "d.db"), func() {})
	if v := updater.ReadHealth(filepath.Dir(plan)); v != "" {
		t.Fatalf("health %q was reported before the page was shown", v)
	}
	s.RecordStateSyncCompleted(0) // an empty list has cursor 0
	if v := updater.ReadHealth(filepath.Dir(plan)); v != "0.9.9" {
		t.Fatalf("health %q after the page has connected", v)
	}
}

// The signing step reads these fields of --print-build-info.
func TestPrintedBuildInfo(t *testing.T) {
	out, err := os.Create(filepath.Join(t.TempDir(), "info.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stdout := os.Stdout
	os.Stdout = out
	code, handled := runInformationCommand([]string{"--print-build-info"})
	os.Stdout = stdout
	data, err := os.ReadFile(out.Name())
	if code != 0 || !handled || err != nil {
		t.Fatalf("code %d handled %v: %v", code, handled, err)
	}
	var info struct {
		Version        string `json:"version"`
		Commit         string `json:"commit"`
		ReleaseUpdates bool   `json:"releaseUpdates"`
	}
	if err := json.Unmarshal(data, &info); err != nil || info.Version != buildinfo.Current().Version || info.Commit == "" || !info.ReleaseUpdates {
		t.Fatalf("%s: %v", data, err)
	}
}

// releaseServer publishes one signed release and returns an update service that finds it.
func releaseServer(t *testing.T, version string) *updater.Service {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	installer := []byte("installer " + version)
	sum := sha256.Sum256(installer)
	name := "GoDownloader-" + version + "-setup.exe"
	manifest, _ := json.Marshal(updater.Manifest{Schema: 1, App: updater.AppName, Version: version,
		Installer: updater.Installer{Name: name, Size: int64(len(installer)), SHA256: hex.EncodeToString(sum[:])}})
	files := map[string][]byte{
		updater.ManifestAsset:  manifest,
		updater.SignatureAsset: []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, manifest))),
		name:                   installer,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if data, ok := files[filepath.Base(r.URL.Path)]; ok {
			_, _ = w.Write(data)
			return
		}
		var assets []map[string]any
		for name, data := range files {
			assets = append(assets, map[string]any{"name": name, "size": len(data), "url": fmt.Sprintf("http://%s/%s", r.Host, name)})
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"tag_name": "v" + version, "assets": assets}})
	}))
	t.Cleanup(srv.Close)
	client := updater.NewClient([]ed25519.PublicKey{pub})
	client.HTTP = srv.Client()
	client.APIBase, client.RequireHTTPS, client.AllowedHosts = srv.URL, false, map[string]bool{"127.0.0.1": true}
	return updater.NewService(updater.Options{CurrentVersion: "0.9.3", DataDir: t.TempDir(), Client: client})
}

// --trigger-update installs an update from every point the user may have reached by hand.
func TestTriggeredUpdate(t *testing.T) {
	for name, prepare := range map[string]func(*updater.Service){
		"nothing done yet":   func(*updater.Service) {},
		"already found":      func(u *updater.Service) { u.Check(context.Background()) },
		"already downloaded": func(u *updater.Service) { u.Check(context.Background()); u.Download(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			u := releaseServer(t, "0.9.4")
			self := filepath.Join(t.TempDir(), "GoDownloader.exe")
			if err := os.WriteFile(self, []byte("program"), 0o755); err != nil {
				t.Fatal(err)
			}
			u.SelfExe = func() (string, error) { return self, nil }
			started := false
			u.StartHelper = func(string, string) error { started = true; return nil }
			prepare(u)
			(&DesktopService{updates: u}).runTriggeredUpdate()
			if !started {
				t.Fatalf("the update was not installed: %+v", u.Status())
			}
		})
	}
}

// Wails reports a cancelled save dialog as an error.
func TestExportSupportBundleCancelled(t *testing.T) {
	s := &DesktopService{}
	s.saveDialogFn = func(string) (string, error) { return "", errors.New("cancelled by user") }
	if r, err := s.ExportSupportBundle(); err != nil || r == nil || r.Status != "cancelled" {
		t.Fatalf("%+v %v", r, err)
	}
	s.saveDialogFn = func(string) (string, error) { return "", errors.New("access denied") }
	if _, err := s.ExportSupportBundle(); err == nil {
		t.Fatal("a dialog that cannot be shown must be an error")
	}
}
