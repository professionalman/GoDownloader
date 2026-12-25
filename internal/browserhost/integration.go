package browserhost

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"downloader/extension"
)

// hostName is the name under which the extension asks the browser for GoDownloader.
const hostName = "com.godownloader.browser"

// Browser is a browser, or a group of browsers, that can be connected.
type Browser struct {
	ID   string
	Name string
	key  string // below HKEY_CURRENT_USER
}

// Browsers lists the places documented for Chrome (developer.chrome.com, "Native messaging") and Edge (learn.microsoft.com,
// "Native messaging"). Browsers made from Chromium without Google's branding, such as Brave, read the entry of Chromium
// and then the one of Chrome (chrome/browser/extensions/api/messaging/launch_context_win.cc).
var Browsers = []Browser{
	{ID: "chrome", Name: "Google Chrome", key: `Software\Google\Chrome\NativeMessagingHosts\` + hostName},
	{ID: "edge", Name: "Microsoft Edge", key: `Software\Microsoft\Edge\NativeMessagingHosts\` + hostName},
	{ID: "chromium", Name: "Brave and other Chromium browsers", key: `Software\Chromium\NativeMessagingHosts\` + hostName},
}

// Registry reads and changes the default value of keys below HKEY_CURRENT_USER.
type Registry interface {
	Get(key string) (string, error) // "" when the key does not exist
	Set(key, value string) error
	Delete(key string) error
}

// Integration switches the connection to a browser on and off. What is switched on is only stored in the registry: a
// browser is connected when its entry names the file of this data folder.
type Integration struct {
	folder   string
	program  string
	registry Registry
	mu       sync.Mutex
}

// NewIntegration connects browsers with program, the running GoDownloader.exe, and keeps its files below dataRoot.
func NewIntegration(dataRoot, program string, registry Registry) *Integration {
	return &Integration{folder: filepath.Join(dataRoot, "browser"), program: program, registry: registry}
}

// The uninstaller contains this path too (build/windows/installer.nsi).
func (i *Integration) hostFile() string { return filepath.Join(i.folder, hostName+".json") }

// ExtensionFolder is the folder the user loads into the browser.
func (i *Integration) ExtensionFolder() string { return filepath.Join(i.folder, "extension") }

// Connected returns the IDs of the browsers that are switched on.
func (i *Integration) Connected() (map[string]bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.connected()
}

func (i *Integration) connected() (map[string]bool, error) {
	on := map[string]bool{}
	for _, b := range Browsers {
		value, err := i.registry.Get(b.key)
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(value, i.hostFile()) {
			on[b.ID] = true
		}
	}
	return on, nil
}

// Set switches the connection to a browser on or off.
func (i *Integration) Set(id string, on bool) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	var browser *Browser
	for n := range Browsers {
		if Browsers[n].ID == id {
			browser = &Browsers[n]
		}
	}
	if browser == nil {
		return fmt.Errorf("unknown browser %q", id)
	}
	if on {
		if err := i.writeFiles(); err != nil {
			return err
		}
		return i.registry.Set(browser.key, i.hostFile())
	}
	connected, err := i.connected()
	if err != nil || !connected[id] { // an entry of somebody else stays
		return err
	}
	if err := i.registry.Delete(browser.key); err != nil {
		return err
	}
	if len(connected) > 1 {
		return nil
	}
	// The extension folder stays: a browser that still has the extension would complain about missing files.
	if err := os.Remove(i.hostFile()); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Repair writes the files again when a browser is connected and they are missing or belong to another version or place
// of GoDownloader.
func (i *Integration) Repair() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	connected, err := i.connected()
	if err != nil || len(connected) == 0 {
		return err
	}
	return i.writeFiles()
}

func (i *Integration) writeFiles() error {
	err := fs.WalkDir(extension.Files, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := extension.Files.ReadFile(name)
		if err != nil {
			return err
		}
		return writeIfChanged(filepath.Join(i.ExtensionFolder(), filepath.FromSlash(name)), data)
	})
	if err != nil {
		return err
	}
	host, err := json.MarshalIndent(map[string]any{
		"name":            hostName,
		"description":     "Passes downloads from the browser to GoDownloader",
		"path":            i.program,
		"type":            "stdio",
		"allowed_origins": []string{Origin},
	}, "", "  ")
	if err != nil {
		return err
	}
	return writeIfChanged(i.hostFile(), host)
}

// writeIfChanged replaces a file in one step, so that a browser never reads half of it.
func writeIfChanged(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
