//go:build windows

package main

import (
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// readWebView2Probe reads the `pv` value of keyPath under root with the given extra access flags (for example
// registry.WOW64_32KEY). Only a read is performed.
func readWebView2Probe(scope string, root registry.Key, keyPath string, viewFlags uint32) webView2Probe {
	k, err := registry.OpenKey(root, keyPath, registry.QUERY_VALUE|viewFlags)
	if err != nil {
		return webView2Probe{Scope: scope}
	}
	defer k.Close()
	v, _, err := k.GetStringValue("pv")
	if err != nil {
		return webView2Probe{Scope: scope}
	}
	return webView2Probe{Scope: scope, Found: true, Version: v}
}

// detectWebView2 probes Microsoft's documented locations. The per-machine key is read through the 32-bit registry
// view: on 64-bit Windows that is HKLM\SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{…}, on 32-bit Windows
// (where the flag is ignored) HKLM\SOFTWARE\Microsoft\EdgeUpdate\Clients\{…} — exactly the two documented paths.
func detectWebView2() webView2Status {
	st := evaluateWebView2([]webView2Probe{
		readWebView2Probe("per-machine", registry.LOCAL_MACHINE, webView2ClientKey, registry.WOW64_32KEY),
		readWebView2Probe("per-user", registry.CURRENT_USER, webView2ClientKey, 0),
	})
	// OBS-8: also evaluate exactly what the window framework will load.
	st.LoaderChecked = true
	st.LoaderFound, st.LoaderFolder = evaluateWebView2Loader(readWebView2LoaderProbes())
	return st
}

// webView2ClientStateKey is the per-channel EdgeUpdate ClientState key the Wails loader reads (stable, beta, dev,
// canary — the loader's kChannelUuid order).
const webView2ClientStateKey = `Software\Microsoft\EdgeUpdate\ClientState\`

var webView2LoaderChannels = []struct{ name, uuid string }{
	{"", "{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}"},
	{"beta", "{2CD8A007-E189-409D-A2C8-9AF4EF3C72AA}"},
	{"dev", "{0D50BFEC-CD6A-4F9A-964C-C7416E3ACB10}"},
	{"canary", "{65C35B14-6C1D-4122-AC46-7148CC9D6497}"},
}

// webView2ArchDir is the loader's architecture sub-folder for this build.
func webView2ArchDir() string {
	switch runtime.GOARCH {
	case "arm64":
		return "arm64"
	case "386":
		return "x86"
	}
	return "x64"
}

// readWebView2LoaderProbe reads one ClientState location the way the Wails loader does (32-bit registry view).
func readWebView2LoaderProbe(scope, channel string, root registry.Key, keyPath string) webView2LoaderProbe {
	p := webView2LoaderProbe{Scope: scope, Channel: channel}
	k, err := registry.OpenKey(root, keyPath, registry.READ|registry.WOW64_32KEY)
	if err != nil {
		return p
	}
	defer k.Close()
	folder, _, err := k.GetStringValue("EBWebView")
	if err != nil || folder == "" {
		return p
	}
	p.Folder = folder
	if _, statErr := os.Stat(filepath.Join(folder, "EBWebView", webView2ArchDir(), "EmbeddedBrowserWebView.dll")); statErr == nil {
		p.DLLExists = true
	}
	return p
}

func readWebView2LoaderProbes() []webView2LoaderProbe {
	probes := make([]webView2LoaderProbe, 0, 2*len(webView2LoaderChannels))
	for _, ch := range webView2LoaderChannels {
		key := webView2ClientStateKey + ch.uuid
		probes = append(probes,
			readWebView2LoaderProbe("per-machine", ch.name, registry.LOCAL_MACHINE, key),
			readWebView2LoaderProbe("per-user", ch.name, registry.CURRENT_USER, key),
		)
	}
	return probes
}

// showWebView2MissingError reports the missing Runtime with a native dialog (no webview required).
func showWebView2MissingError(message string) {
	title, _ := windows.UTF16PtrFromString("GoDownloader — WebView2 Runtime required")
	msg, _ := windows.UTF16PtrFromString(message)
	windows.MessageBox(0, msg, title, windows.MB_OK|windows.MB_ICONERROR)
}
