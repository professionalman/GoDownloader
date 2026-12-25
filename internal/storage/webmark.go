package storage

import (
	"net/url"
	"strings"
)

// webMark is the content of the mark Windows puts on files from the internet. It names the server only: a full link can
// contain a password or an access key.
func webMark(source string) string {
	mark := "[ZoneTransfer]\r\nZoneId=3\r\n"
	if u, err := url.Parse(source); err == nil && u.Hostname() != "" {
		host := u.Hostname()
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		mark += "HostUrl=" + u.Scheme + "://" + host + "/\r\n"
	}
	return mark
}
