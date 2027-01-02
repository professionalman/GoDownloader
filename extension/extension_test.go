package extension

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"slices"
	"strings"
	"testing"
)

type manifest struct {
	Key             string            `json:"key"`
	ManifestVersion int               `json:"manifest_version"`
	Version         string            `json:"version"`
	Permissions     []string          `json:"permissions"`
	Icons           map[string]string `json:"icons"`
	Background      struct {
		ServiceWorker string `json:"service_worker"`
	} `json:"background"`
	Action struct {
		DefaultPopup string            `json:"default_popup"`
		DefaultIcon  map[string]string `json:"default_icon"`
	} `json:"action"`
}

func readManifest(t *testing.T) (manifest, map[string]any) {
	t.Helper()
	data, err := Files.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	var all map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	return m, all
}

// Browsers make the ID from the first half of the SHA-256 of the public key, written with the letters a to p.
func TestIDBelongsToTheKeyOfTheManifest(t *testing.T) {
	m, _ := readManifest(t)
	key, err := base64.StdEncoding.DecodeString(m.Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x509.ParsePKIXPublicKey(key); err != nil {
		t.Fatalf("the key is not a public key: %v", err)
	}
	sum := sha256.Sum256(key)
	var id strings.Builder
	for _, b := range sum[:16] {
		id.WriteByte('a' + b>>4)
		id.WriteByte('a' + b&15)
	}
	if id.String() != ID {
		t.Fatalf("the key gives the ID %s, not %s", id.String(), ID)
	}
}

// After an update, Edge went on with the old background script because the new one had the same name.
func TestEveryVersionHasItsOwnWorker(t *testing.T) {
	m, _ := readManifest(t)
	if want := "worker-" + m.Version + ".js"; m.Background.ServiceWorker != want {
		t.Fatalf("the background script is %s, not %s", m.Background.ServiceWorker, want)
	}
	script, err := Files.ReadFile(m.Background.ServiceWorker)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "import './background.js'") {
		t.Fatalf("%s does not load background.js", m.Background.ServiceWorker)
	}
}

// PRIVACY.md promises that the extension cannot read pages, cookies or the history.
func TestManifestAsksForNoAccessToPages(t *testing.T) {
	m, all := readManifest(t)
	if m.ManifestVersion != 3 {
		t.Fatalf("manifest version %d", m.ManifestVersion)
	}
	if !slices.Equal(m.Permissions, []string{"contextMenus", "downloads", "nativeMessaging", "storage"}) {
		t.Fatalf("permissions = %v", m.Permissions)
	}
	for _, name := range []string{"host_permissions", "optional_permissions", "optional_host_permissions", "content_scripts"} {
		if _, found := all[name]; found {
			t.Fatalf("the manifest contains %s", name)
		}
	}
}

// A file that is missing in the program would only be noticed when the browser loads the extension.
func TestFilesOfTheManifestAreIncluded(t *testing.T) {
	m, _ := readManifest(t)
	files := []string{m.Background.ServiceWorker, m.Action.DefaultPopup, "shared.js", "popup.js", "popup.css"}
	for _, icons := range []map[string]string{m.Icons, m.Action.DefaultIcon} {
		for _, icon := range icons {
			files = append(files, icon)
		}
	}
	for _, name := range files {
		if info, err := fs.Stat(Files, name); err != nil || info.Size() == 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
}
