package sysproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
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
		"ftp://files.corp.example/a.zip":   "http://10.9.8.7:3128",
		"ftps://public.example/a.zip":      "",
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
	t.Cleanup(unreachable.Clear)
	Unreachable("p1:80")
	Unreachable("p2:3128")
	for in, want := range map[string]string{
		"p1; p2:8080":              "http://p2:8080",
		"https://p2:3128; p3:8080": "http://p3:8080",
		"p1:80; p2:3128":           "http://p1:80", // none is known to work: the first one again
	} {
		if got := firstWinHTTPProxy(in, u); got == nil || got.String() != want {
			t.Errorf("firstWinHTTPProxy(%q) with dead proxies = %v, want %q", in, got, want)
		}
	}
	if newPACResolver("", false) != nil {
		t.Fatal("no automatic configuration must mean no resolver")
	}
	_, _ = autoProxyConfig() // reads the user's setting read-only
}

// End to end: a client that uses Proxy goes through the proxy a PAC script chooses.
func TestClientUsesPACChosenProxy(t *testing.T) {
	withoutEnvironment(t)
	var asked string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.String() // a forward proxy receives the absolute address
		_, _ = w.Write([]byte("through the proxy"))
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
	configured(t, resolve, nil)

	client := &http.Client{Transport: &http.Transport{Proxy: Proxy, DisableKeepAlives: true}}
	// A host name that does not resolve: the request can only succeed through the proxy the script names.
	resp, err := client.Get("http://pac-origin.invalid/file.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); string(body) != "through the proxy" || asked != "http://pac-origin.invalid/file.txt" {
		t.Fatalf("%q, the proxy was asked for %q", body, asked)
	}
}
