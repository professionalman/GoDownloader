package browserhost

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"downloader/extension"
)

type fakeRegistry map[string]string

func (r fakeRegistry) Get(key string) (string, error) { return r[key], nil }
func (r fakeRegistry) Set(key, value string) error    { r[key] = value; return nil }
func (r fakeRegistry) Delete(key string) error        { delete(r, key); return nil }

const (
	chromeKey = `Software\Google\Chrome\NativeMessagingHosts\com.godownloader.browser`
	edgeKey   = `Software\Microsoft\Edge\NativeMessagingHosts\com.godownloader.browser`
)

func readHostFile(t *testing.T, path string) (host struct {
	Name           string   `json:"name"`
	Path           string   `json:"path"`
	Type           string   `json:"type"`
	AllowedOrigins []string `json:"allowed_origins"`
}) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &host); err != nil {
		t.Fatal(err)
	}
	return host
}

func TestIntegration_OnAndOff(t *testing.T) {
	dataRoot, reg := t.TempDir(), fakeRegistry{}
	i := NewIntegration(dataRoot, `C:\Programs\GoDownloader.exe`, reg)
	hostFile := filepath.Join(dataRoot, "browser", "com.godownloader.browser.json")
	if err := i.Repair(); err != nil {
		t.Fatal(err)
	}
	if files, _ := os.ReadDir(dataRoot); len(files) != 0 {
		t.Fatalf("files although nothing is switched on: %v", files)
	}

	for _, id := range []string{"chrome", "edge"} {
		if err := i.Set(id, true); err != nil {
			t.Fatal(err)
		}
	}
	if reg[chromeKey] != hostFile || reg[edgeKey] != hostFile || len(reg) != 2 {
		t.Fatalf("registry = %v", reg)
	}
	host := readHostFile(t, hostFile)
	if host.Name != "com.godownloader.browser" || host.Path != `C:\Programs\GoDownloader.exe` || host.Type != "stdio" ||
		len(host.AllowedOrigins) != 1 || host.AllowedOrigins[0] != "chrome-extension://"+extension.ID+"/" {
		t.Fatalf("host file = %+v", host)
	}
	want, _ := extension.Files.ReadFile("icons/16.png")
	if got, err := os.ReadFile(filepath.Join(i.ExtensionFolder(), "icons", "16.png")); err != nil || string(got) != string(want) {
		t.Fatalf("icon: %d bytes, %v", len(got), err)
	}

	if err := i.Set("chrome", false); err != nil {
		t.Fatal(err)
	}
	if on, err := i.Connected(); err != nil || on["chrome"] || !on["edge"] {
		t.Fatalf("connected = %v, %v", on, err)
	}
	readHostFile(t, hostFile) // Edge still needs it
	if err := i.Set("edge", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(hostFile); !errors.Is(err, fs.ErrNotExist) || len(reg) != 0 {
		t.Fatalf("host file: %v, registry = %v", err, reg)
	}
	if err := i.Set("netscape", true); err == nil {
		t.Fatal("an unknown browser was switched on")
	}
}

func TestIntegration_KeepsEntriesOfOtherPrograms(t *testing.T) {
	reg := fakeRegistry{chromeKey: `D:\Other\host.json`}
	i := NewIntegration(t.TempDir(), "GoDownloader.exe", reg)
	if on, err := i.Connected(); err != nil || on["chrome"] {
		t.Fatalf("connected = %v, %v", on, err)
	}
	if err := i.Set("chrome", false); err != nil || reg[chromeKey] == "" {
		t.Fatalf("%v, registry = %v", err, reg)
	}
}

func TestIntegration_RepairsAfterAnUpdateOrMove(t *testing.T) {
	dataRoot, reg := t.TempDir(), fakeRegistry{}
	if err := NewIntegration(dataRoot, `C:\Old\GoDownloader.exe`, reg).Set("edge", true); err != nil {
		t.Fatal(err)
	}
	moved := NewIntegration(dataRoot, `D:\New\GoDownloader.exe`, reg)
	script := filepath.Join(moved.ExtensionFolder(), "background.js")
	if err := os.WriteFile(script, []byte("// another version"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(moved.ExtensionFolder(), "manifest.json")); err != nil {
		t.Fatal(err)
	}
	if err := moved.Repair(); err != nil {
		t.Fatal(err)
	}
	if path := readHostFile(t, reg[edgeKey]).Path; path != `D:\New\GoDownloader.exe` {
		t.Fatalf("path = %s", path)
	}
	for _, name := range []string{"background.js", "manifest.json"} {
		want, _ := extension.Files.ReadFile(name)
		if got, err := os.ReadFile(filepath.Join(moved.ExtensionFolder(), name)); err != nil || string(got) != string(want) {
			t.Fatalf("%s was not repaired: %v", name, err)
		}
	}
}
