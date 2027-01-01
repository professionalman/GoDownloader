package networkpolicy

import (
	"net/url"
	"strings"
)

var defaultPorts = map[string]string{"http": "80", "https": "443", "ftp": "21", "ftps": "990"}

// SameServer reports whether what the user entered for a may be sent to b: the same origin, or the same host with
// encryption instead of without.
func SameServer(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		return defaultPorts[u.Scheme]
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return (a.Scheme == b.Scheme && port(a) == port(b)) || (a.Scheme == "http" && port(a) == "80" && b.Scheme == "https" && port(b) == "443")
}

// maxReferrer is the length up to which browsers send a whole address as Referer.
const maxReferrer = 4096

// Referrer returns what a browser tells the server of target about the page with the link: the whole address on the same
// server, otherwise only the name of the site, and nothing when the page was encrypted and the target is not
// ("strict-origin-when-cross-origin", the default of browsers).
func Referrer(page, target string) string {
	from, err := url.Parse(page)
	if err != nil || from.Host == "" {
		return ""
	}
	to, err := url.Parse(target)
	if err != nil || (from.Scheme == "https" && to.Scheme != "https") {
		return ""
	}
	if from.Scheme == to.Scheme && strings.EqualFold(from.Host, to.Host) && len(page) <= maxReferrer {
		return page
	}
	return from.Scheme + "://" + from.Host + "/"
}
