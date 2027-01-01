package networkpolicy

import (
	"net/url"
	"strings"
	"testing"
)

func TestSameServer(t *testing.T) {
	for _, c := range []struct {
		from, to string
		want     bool
	}{
		{"https://h/a", "https://H/b", true},
		{"https://h/a", "https://h:443/b", true},
		{"http://h/a", "https://h/b", true},
		{"https://h/a", "http://h/b", false},
		{"https://h/a", "https://h:8443/b", false},
		{"http://h:8080/a", "https://h/b", false},
		{"https://h/a", "https://x.h/b", false},
	} {
		from, _ := url.Parse(c.from)
		to, _ := url.Parse(c.to)
		if got := SameServer(from, to); got != c.want {
			t.Errorf("%s to %s: %v", c.from, c.to, got)
		}
	}
}

func TestReferrer(t *testing.T) {
	for _, c := range []struct{ page, target, want string }{
		{"https://example.com/list?id=1", "https://example.com/a.zip", "https://example.com/list?id=1"},
		{"https://example.com/list?id=1", "https://files.example.com/a.zip", "https://example.com/"},
		{"http://example.com/list", "https://example.com/a.zip", "http://example.com/"},
		{"https://example.com/list", "http://example.com/a.zip", ""},
		{"https://example.com/list", "https://me:secret@example.com/a.zip", "https://example.com/list"},
		{"https://example.com/" + strings.Repeat("a", 5000), "https://example.com/a.zip", "https://example.com/"},
		{"https://example.com/list", "magnet:?xt=urn:btih:abc", ""},
		{"", "https://example.com/a.zip", ""},
	} {
		if got := Referrer(c.page, c.target); got != c.want {
			t.Errorf("%s -> %s: %q, want %q", c.page, c.target, got, c.want)
		}
	}
}
