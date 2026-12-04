package nativehttp

import (
	"net/http"
	"net/url"
	"reflect"
	"testing"
)

func TestParseWinINetProxy(t *testing.T) {
	if parseWinINetProxy("", "") != nil || parseWinINetProxy("socks=s:1080", "") != nil {
		t.Fatal("empty or SOCKS-only configuration must mean no proxy")
	}
	one := parseWinINetProxy("proxy.corp:8080", "<local>;*.intra.corp;10.*;exact.example")
	per := parseWinINetProxy("http=h.corp:3128;https=s.corp:3129;socks=x:1", "")
	httpOnly := parseWinINetProxy("http=h.corp:3128", "")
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

func TestSystemProxyPrefersEnvironment(t *testing.T) {
	// net/http reads the proxy environment variables once per process, so check which function is chosen rather
	// than resolving a URL.
	t.Setenv("HTTPS_PROXY", "http://env.proxy:1")
	if reflect.ValueOf(systemProxyFunc()).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() {
		t.Fatal("environment variables must win over the Windows setting")
	}
}

func TestReadSystemProxyDoesNotFail(t *testing.T) {
	_ = readSystemProxy() // reads the real user setting read-only; nil or a parsed proxy are both valid
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	if systemProxyFunc() == nil {
		t.Fatal("nil proxy func")
	}
}
