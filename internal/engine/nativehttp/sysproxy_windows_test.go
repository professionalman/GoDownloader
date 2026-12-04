package nativehttp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

const testPAC = `function FindProxyForURL(url, host) {
  if (dnsDomainIs(host, ".corp.example")) return "PROXY 10.9.8.7:3128";
  if (host == "multi.example") return "PROXY 10.0.0.1:1; PROXY 10.0.0.2:2";
  return "DIRECT";
}`

// A real PAC script, served locally, evaluated by WinHTTP. The user's own proxy settings are not read or changed.
func TestPACScriptEvaluatedByWinHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
		_, _ = w.Write([]byte(testPAC))
	}))
	defer srv.Close()
	resolve := sharedPACResolver(srv.URL+"/proxy.pac", false)
	if resolve == nil {
		t.Skip("WinHTTP is not available")
	}
	for in, want := range map[string]string{
		"https://files.corp.example/a.zip": "http://10.9.8.7:3128",
		"http://multi.example/b":           "http://10.0.0.1:1",
		"https://public.example/c":         "",
	} {
		u, _ := url.Parse(in)
		got, ok := resolve(u)
		if !ok {
			t.Fatalf("%s: PAC not evaluated", in)
		}
		gs := ""
		if got != nil {
			gs = got.String()
		}
		if gs != want {
			t.Errorf("%s -> %q, want %q", in, gs, want)
		}
	}
	// Same configuration: the shared resolver is reused.
	if again := sharedPACResolver(srv.URL+"/proxy.pac", false); again == nil {
		t.Fatal("resolver not reused")
	}
}

func TestUnreachablePACFallsBack(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	resolve := sharedPACResolver(srv.URL+"/missing.pac", false)
	if resolve == nil {
		t.Skip("WinHTTP is not available")
	}
	u, _ := url.Parse("https://example.com/x")
	if _, ok := resolve(u); ok {
		t.Fatal("a missing PAC script must report 'not evaluated' so the manual proxy applies")
	}
}

func TestFirstWinHTTPProxy(t *testing.T) {
	u, _ := url.Parse("https://a.example/")
	cases := map[string]string{
		"p1:8080; p2:8080":   "http://p1:8080",
		"http=h:1;https=s:2": "http://s:2",
		"https://secure:443": "https://secure:443",
		"":                   "",
	}
	for in, want := range cases {
		got := firstWinHTTPProxy(in, u)
		gs := ""
		if got != nil {
			gs = got.String()
		}
		if gs != want {
			t.Errorf("firstWinHTTPProxy(%q) = %q, want %q", in, gs, want)
		}
	}
	if newPACResolver("", false) != nil {
		t.Fatal("no automatic configuration must mean no resolver")
	}
	_, _ = autoProxyConfig() // reads the user's setting read-only
}

// End to end: with the "system" proxy mode, a download goes through the proxy the PAC script chooses.
func TestDownloadUsesPACChosenProxy(t *testing.T) {
	content := []byte("served-through-the-pac-proxy")
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"p"`)
		_, _ = w.Write(content)
	}))
	defer origin.Close()
	ou, _ := url.Parse(origin.URL)
	var proxied []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied = append(proxied, r.URL.String()) // a forward proxy receives the absolute URL
		out := r.Clone(r.Context())
		out.RequestURI = ""
		if out.URL.Hostname() == "pac-origin.invalid" { // only the proxy knows where this host is
			out.URL.Host = ou.Host
			out.Host = ou.Host
		}
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()
	pu, _ := url.Parse(proxy.URL)
	pac := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`function FindProxyForURL(url, host) { if (host == "pac-origin.invalid") return "PROXY ` + pu.Host + `"; return "DIRECT"; }`))
	}))
	defer pac.Close()

	resolve := sharedPACResolver(pac.URL+"/e2e.pac", false)
	if resolve == nil {
		t.Skip("WinHTTP is not available")
	}
	oldAuto, oldManual := automaticProxyFn, readSystemProxyFn
	automaticProxyFn = func() func(*url.URL) (*url.URL, bool) { return resolve }
	readSystemProxyFn = func() *systemProxy { return nil }
	defer func() { automaticProxyFn, readSystemProxyFn = oldAuto, oldManual }()
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(k, "")
	}

	e, _ := testEngine()
	// A host name that does not resolve: the download can only succeed through the proxy the script names.
	j := testJob("job_pac", "http://pac-origin.invalid/file.txt")
	j.NetworkPolicy.Proxy = networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeSystem}
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, content)
	if len(proxied) == 0 || proxied[0] != "http://pac-origin.invalid/file.txt" {
		t.Fatalf("download did not go through the PAC proxy: %v", proxied)
	}
}
