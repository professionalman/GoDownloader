package sysproxy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
)

func TestParseWinINetProxy(t *testing.T) {
	if parseWinINetProxy("", "") != nil || parseWinINetProxy(" ; ", "") != nil {
		t.Fatal("an empty configuration must mean no proxy")
	}
	one := parseWinINetProxy("proxy.corp:8080", "<local>;*.intra.corp;10.*;exact.example")
	per := parseWinINetProxy("http=h.corp:3128;https=s.corp:3129;socks=x:1", "")
	httpOnly := parseWinINetProxy("http=h.corp:3128", "")
	tunnel := parseWinINetProxy("http=h.corp:3128;socks=s.corp:1080", "")
	ftp := parseWinINetProxy("ftp=f.corp:2121", "ftp://std.corp:21")
	list := parseWinINetProxy("p1.corp:80;p2.corp:80", "<local>;server.corp:8443;*.wild.corp:9000;https://sec.corp;std.corp:443;[fd00::5]")
	cases := []struct {
		p    *systemProxy
		in   string
		want string
	}{
		{one, "https://files.example.com/a", "http://proxy.corp:8080"},
		{one, "http://files.example.com/a", "http://proxy.corp:8080"},
		{one, "http://fileserver/a", ""},       // <local>
		{one, "https://wiki.intra.corp/a", ""}, // wildcard bypass
		{one, "http://10.1.2.3/a", ""},         // address wildcard
		{one, "https://exact.example/a", ""},   // exact entry
		{one, "http://127.0.0.1:8080/a", ""},   // loopback is never proxied
		{one, "http://localhost/a", ""},
		{per, "http://a.example/x", "http://h.corp:3128"},
		{per, "https://a.example/x", "http://s.corp:3129"},
		{httpOnly, "https://a.example/x", ""}, // no https entry: direct
		{tunnel, "http://a.example/x", "http://h.corp:3128"},
		{tunnel, "https://a.example/x", "socks5://s.corp:1080"},
		{one, "ftp://files.example.com/a", "http://proxy.corp:8080"},
		{httpOnly, "ftp://a.example/x", ""},
		{tunnel, "ftp://a.example/x", "socks5://s.corp:1080"},
		{ftp, "ftps://a.example/x", "http://f.corp:2121"},
		{ftp, "http://a.example/x", ""},
		{ftp, "ftp://std.corp/x", ""},
		{list, "https://a.example/x", "http://p1.corp:80"},
		{list, "https://server.corp:8443/x", ""},
		{list, "https://server.corp/x", "http://p1.corp:80"},
		{list, "http://a.wild.corp:9000/x", ""},
		{list, "https://sec.corp/x", ""},
		{list, "http://sec.corp/x", "http://p1.corp:80"},
		{list, "https://std.corp/x", ""},
		{list, "http://[fd00::5]/x", ""},
		{list, "http://[2001:db8::1]/x", "http://p1.corp:80"}, // an address is not a local name
	}
	for _, c := range cases {
		u, _ := url.Parse(c.in)
		got, err := c.p.proxyFor(u)
		if err != nil {
			t.Fatal(err)
		}
		gs := ""
		if got != nil {
			gs = got.String()
		}
		if gs != c.want {
			t.Errorf("proxyFor(%s) = %q, want %q", c.in, gs, c.want)
		}
	}
	if u, _ := parseWinINetProxy("https://secure.corp:443", "").proxyFor(&url.URL{Scheme: "http", Host: "a.b"}); u.String() != "https://secure.corp:443" {
		t.Errorf("explicit scheme kept: %v", u)
	}
}

// withoutEnvironment hides proxy environment variables of the PC the test runs on.
func withoutEnvironment(t *testing.T) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(k, "")
	}
}

// configured replaces the user's configuration, which tests must neither depend on nor change.
func configured(t *testing.T, auto func(*url.URL) (*url.URL, bool), manual *systemProxy) {
	oldAuto, oldManual := automaticProxyFn, readSystemProxyFn
	automaticProxyFn = func() func(*url.URL) (*url.URL, bool) { return auto }
	readSystemProxyFn = func() *systemProxy { return manual }
	t.Cleanup(func() { automaticProxyFn, readSystemProxyFn = oldAuto, oldManual })
}

func TestProxyOrder(t *testing.T) {
	withoutEnvironment(t)
	req, _ := http.NewRequest(http.MethodGet, "https://files.example/x", nil)
	manual := parseWinINetProxy("manual.corp:8080", "")
	script := &url.URL{Scheme: "http", Host: "script.corp:3128"}
	for name, c := range map[string]struct {
		auto   func(*url.URL) (*url.URL, bool)
		manual *systemProxy
		want   string
	}{
		"nothing configured":               {nil, nil, ""},
		"manual":                           {nil, manual, "http://manual.corp:8080"},
		"script before manual":             {func(*url.URL) (*url.URL, bool) { return script, true }, manual, "http://script.corp:3128"},
		"script says direct":               {func(*url.URL) (*url.URL, bool) { return nil, true }, manual, ""},
		"script that cannot be evaluated":  {func(*url.URL) (*url.URL, bool) { return nil, false }, manual, "http://manual.corp:8080"},
		"only a script, without an answer": {func(*url.URL) (*url.URL, bool) { return nil, false }, nil, ""},
	} {
		configured(t, c.auto, c.manual)
		got, err := Proxy(req)
		if err != nil {
			t.Fatal(err)
		}
		gs := ""
		if got != nil {
			gs = got.String()
		}
		if gs != c.want {
			t.Errorf("%s: %q, want %q", name, gs, c.want)
		}
	}
}

// Windows can take half a minute to answer when the server of the script is silent.
func TestCancelledRequestDoesNotWaitForWindows(t *testing.T) {
	withoutEnvironment(t)
	answer := make(chan struct{})
	defer close(answer)
	configured(t, func(*url.URL) (*url.URL, bool) { <-answer; return nil, true }, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://files.example/x", nil)
	if _, err := Proxy(req); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestEnvironmentWinsOverWindows(t *testing.T) {
	withoutEnvironment(t)
	configured(t, func(*url.URL) (*url.URL, bool) { t.Error("the Windows configuration was asked"); return nil, true }, nil)
	t.Setenv("HTTPS_PROXY", "http://env.proxy:1")
	// net/http reads the variables only once per process, so the result cannot be checked, only who was asked.
	req, _ := http.NewRequest(http.MethodGet, "https://files.example/x", nil)
	if _, err := Proxy(req); err != nil {
		t.Fatal(err)
	}
}

func TestReadSystemProxyDoesNotFail(t *testing.T) {
	_ = readSystemProxy() // reads the real user setting read-only; nil or a parsed proxy are both valid
}
