package main

import (
	"strconv"
	"strings"
)

// WebView2 Runtime detection follows Microsoft's documented approach ("Detect if a WebView2 Runtime is already
// installed", Distribute your app and the WebView2 Runtime): read the `pv` (REG_SZ) value of the Evergreen
// Runtime's EdgeUpdate client key, per-machine (HKLM, 32-bit registry view — WOW6432Node on 64-bit Windows) and
// per-user (HKCU). The Runtime is installed if at least one location holds a version greater than 0.0.0.0; a
// missing key, an empty value, or 0.0.0.0 means "not installed". No minimum version is asserted: the Evergreen
// Runtime updates itself, and GoDownloader does not check a feature level.

// webView2ClientKey is the Evergreen WebView2 Runtime client key (relative to HKLM\SOFTWARE or HKCU\Software).
const webView2ClientKey = `Software\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}`

// webView2Probe is one registry location's observation.
type webView2Probe struct {
	Scope   string // "per-machine" or "per-user"
	Found   bool   // the `pv` value could be read
	Version string // raw `pv` value
}

// webView2Status is the evaluated detection result.
type webView2Status struct {
	Installed bool
	Version   string
	Scope     string

	// OBS-8: the window framework (Wails' WebView2 loader) does not read the `pv` value above. It loads the Runtime
	// from the folder named by the EdgeUpdate *ClientState* key's `EBWebView` value and needs
	// <folder>\EBWebView\<arch>\EmbeddedBrowserWebView.dll. When the two disagree (for example after a Runtime
	// update left `EBWebView` pointing at a removed version folder), the documented check passes while Wails fails
	// with "no webview2 found" and the app ends up as a windowless tray process. LoaderChecked/LoaderFound record
	// the loader-compatible probe; LoaderFolder is the folder it last examined (for the error message).
	LoaderChecked bool
	LoaderFound   bool
	LoaderFolder  string
}

// webView2LoaderProbe is one ClientState location as the Wails loader evaluates it.
type webView2LoaderProbe struct {
	Scope     string // "per-machine" or "per-user"
	Channel   string // "", "beta", "dev", "canary"
	Folder    string // EBWebView value ("" when the key or value is missing)
	DLLExists bool   // <Folder>\EBWebView\<arch>\EmbeddedBrowserWebView.dll exists
}

// webView2LoaderMinimumVersion is the Wails loader's minimum compatible Runtime (kMinimumCompatibleVersion).
const webView2LoaderMinimumVersion = "86.0.616.0"

// loaderVersionCompatible mirrors the Wails loader: the base name of the EBWebView folder must parse as a dotted
// version (at most four numeric parts) not lower than 86.0.616.0.
func loaderVersionCompatible(folder string) bool {
	base := folder
	if i := strings.LastIndexAny(base, `\/`); i >= 0 {
		base = base[i+1:]
	}
	parse := func(v string) ([4]uint64, bool) {
		var out [4]uint64
		parts := strings.Split(v, ".")
		if v == "" || len(parts) > 4 {
			return out, false
		}
		for i, p := range parts {
			n, err := strconv.ParseUint(p, 10, 31)
			if err != nil {
				return out, false
			}
			out[i] = n
		}
		return out, true
	}
	got, ok := parse(base)
	if !ok {
		return false
	}
	min, _ := parse(webView2LoaderMinimumVersion)
	for i := range got {
		if got[i] != min[i] {
			return got[i] > min[i]
		}
	}
	return true
}

// evaluateWebView2Loader applies the Wails loader's rule in its order (channel by channel, per-machine before
// per-user): the first location whose folder is version-compatible and holds the client DLL is used.
func evaluateWebView2Loader(probes []webView2LoaderProbe) (found bool, folder string) {
	lastFolder := ""
	for _, p := range probes {
		if p.Folder == "" {
			continue
		}
		lastFolder = p.Folder
		if loaderVersionCompatible(p.Folder) && p.DLLExists {
			return true, p.Folder
		}
	}
	return false, lastFolder
}

// validWebView2Version reports whether v is a dotted numeric version greater than 0.0.0.0.
func validWebView2Version(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" {
		return false
	}
	nonZero := false
	for _, part := range strings.Split(v, ".") {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return false
		}
		if n > 0 {
			nonZero = true
		}
	}
	return nonZero
}

// evaluateWebView2 applies Microsoft's rule to the probed locations: installed if any location holds a valid
// version. The first valid location (per-machine before per-user) is reported.
func evaluateWebView2(probes []webView2Probe) webView2Status {
	for _, p := range probes {
		if p.Found && validWebView2Version(p.Version) {
			return webView2Status{Installed: true, Version: strings.TrimSpace(p.Version), Scope: p.Scope}
		}
	}
	return webView2Status{}
}

// webView2MissingMessage is shown before any window or background runtime starts when the Runtime is absent.
const webView2MissingMessage = "GoDownloader needs the Microsoft Edge WebView2 Runtime to display its window, " +
	"but the Runtime was not found on this computer.\n\n" +
	"Install the Evergreen WebView2 Runtime from Microsoft " +
	"(https://developer.microsoft.com/microsoft-edge/webview2/), then start GoDownloader again.\n\n" +
	"GoDownloader has not started."

// webView2StartupDecision decides whether the desktop app may start its window and background runtime. A missing
// Runtime stops startup before the core starts, so the app never runs as a headless tray process that looks
// healthy but cannot show its interface.
func webView2StartupDecision(st webView2Status) (proceed bool, message string) {
	if st.LoaderChecked {
		if st.LoaderFound {
			// What the window framework will actually load is present: start, whatever `pv` says.
			return true, ""
		}
		if st.Installed {
			return false, webView2BrokenMessage(st.LoaderFolder)
		}
		return false, webView2MissingMessage
	}
	if st.Installed {
		return true, ""
	}
	return false, webView2MissingMessage
}

// webView2BrokenMessage is shown when the Runtime is registered but the files the window framework loads are
// missing (OBS-8). Startup stops before the core, exactly like a missing Runtime.
func webView2BrokenMessage(folder string) string {
	where := ""
	if folder != "" {
		where = "\n\nRegistered Runtime folder: " + folder
	}
	return "GoDownloader found the Microsoft Edge WebView2 Runtime registered on this computer, " +
		"but its files are missing or out of date, so the window cannot be displayed." + where + "\n\n" +
		"Repair the Runtime: open Settings > Apps > Installed apps, select \"Microsoft Edge WebView2 Runtime\", " +
		"choose Modify > Repair (or reinstall the Evergreen WebView2 Runtime from " +
		"https://developer.microsoft.com/microsoft-edge/webview2/), then start GoDownloader again.\n\n" +
		"GoDownloader has not started."
}
