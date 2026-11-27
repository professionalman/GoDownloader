package main

import (
	"strings"
	"testing"
)

// OBS-8: GoDownloader's startup gate must agree with what the window framework (Wails' WebView2 loader) loads, so
// a registered-but-broken Runtime stops startup with a repair message instead of leaving a windowless tray process.

func TestLoaderVersionCompatible(t *testing.T) {
	cases := map[string]bool{
		`C:\Program Files (x86)\Microsoft\EdgeWebView\Application\158.0.4370.45`: true,
		`C:\x\86.0.616.0`:  true, // the loader's minimum
		`C:\x\86.0.615.99`: false,
		`C:\x\85.9.9.9`:    false,
		`C:\x\notaversion`: false,
		`C:\x\1.2.3.4.5`:   false,
		`C:\x\`:            false,
		`/opt/x/120.0.1.2`: true,
		`120`:              true,
	}
	for folder, want := range cases {
		if got := loaderVersionCompatible(folder); got != want {
			t.Errorf("loaderVersionCompatible(%q) = %v, want %v", folder, got, want)
		}
	}
}

func TestEvaluateWebView2Loader_FollowsLoaderOrder(t *testing.T) {
	stale := `C:\WV\Application\157.0.4341.46`
	fresh := `C:\WV\Application\158.0.4370.45`

	// The Sandbox case: ClientState names a removed 157 folder; the 158 files exist but nothing points at them.
	found, folder := evaluateWebView2Loader([]webView2LoaderProbe{
		{Scope: "per-machine", Folder: stale, DLLExists: false},
		{Scope: "per-user"},
	})
	if found || folder != stale {
		t.Fatalf("stale ClientState must not be found: found=%v folder=%q", found, folder)
	}

	found, folder = evaluateWebView2Loader([]webView2LoaderProbe{
		{Scope: "per-machine", Folder: fresh, DLLExists: true},
	})
	if !found || folder != fresh {
		t.Fatalf("healthy runtime not found: found=%v folder=%q", found, folder)
	}

	// Stable broken, beta healthy: the loader falls through to the next channel.
	found, folder = evaluateWebView2Loader([]webView2LoaderProbe{
		{Scope: "per-machine", Folder: stale},
		{Scope: "per-user"},
		{Scope: "per-machine", Channel: "beta", Folder: fresh, DLLExists: true},
	})
	if !found || folder != fresh {
		t.Fatalf("fallback channel not used: found=%v folder=%q", found, folder)
	}

	// A DLL in a folder below the loader's minimum version is not usable.
	if found, _ := evaluateWebView2Loader([]webView2LoaderProbe{{Folder: `C:\WV\80.0.1.1`, DLLExists: true}}); found {
		t.Fatal("incompatible version accepted")
	}
	if found, folder := evaluateWebView2Loader(nil); found || folder != "" {
		t.Fatal("no probes must mean not found")
	}
}

func TestWebView2StartupDecision_LoaderAware(t *testing.T) {
	// Registered (pv) but the loader's files are gone: stop with the repair message naming the folder.
	ok, msg := webView2StartupDecision(webView2Status{Installed: true, Version: "157.0.4341.46",
		LoaderChecked: true, LoaderFound: false, LoaderFolder: `C:\WV\157.0.4341.46`})
	if ok {
		t.Fatal("broken runtime must not proceed")
	}
	for _, want := range []string{"registered", "missing or out of date", `C:\WV\157.0.4341.46`, "Repair", "has not started"} {
		if !strings.Contains(msg, want) {
			t.Errorf("broken message missing %q: %s", want, msg)
		}
	}

	// Loader finds a usable runtime: proceed even if pv is absent (e.g. only a beta channel is installed).
	if ok, msg := webView2StartupDecision(webView2Status{LoaderChecked: true, LoaderFound: true}); !ok || msg != "" {
		t.Fatalf("usable loader runtime must proceed: %v %q", ok, msg)
	}

	// Neither registered nor loadable: the existing "not found" message.
	ok, msg = webView2StartupDecision(webView2Status{LoaderChecked: true})
	if ok || msg != webView2MissingMessage {
		t.Fatalf("missing runtime: ok=%v msg=%q", ok, msg)
	}

	// Without a loader probe (non-Windows), the documented rule alone decides.
	if ok, _ := webView2StartupDecision(webView2Status{Installed: true}); !ok {
		t.Fatal("installed runtime without loader probe must proceed")
	}
}
