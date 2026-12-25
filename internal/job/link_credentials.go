package job

import (
	"encoding/base64"
	"net/url"
	"strings"

	"downloader/internal/networkpolicy"
)

const linkPasswordNotStorable = "The link contains a password, but secure storage is not available on this PC. Remove the password from the link."

// isTorrentFileLink reports whether an http(s) link names a .torrent file.
func isTorrentFileLink(link string, u *url.URL) bool {
	link, _, _ = strings.Cut(link, "#")
	return strings.HasSuffix(strings.ToLower(link), ".torrent") || strings.HasSuffix(strings.ToLower(u.Path), ".torrent")
}

// withoutLinkCredentials removes "name:password@" from a link and leaves every other character as it is.
func withoutLinkCredentials(link string) string {
	scheme, rest, ok := strings.Cut(link, "://")
	if !ok {
		return link
	}
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	return scheme + "://" + rest[strings.LastIndex(rest[:end], "@")+1:]
}

// withLinkCredentials returns the choices for a job whose link contained credentials, extended by the header that
// sends them. The header is sensitive: its value is stored encrypted and never sent to another host. An Authorization
// header the user entered for the job wins; the link wins over one from Settings.
func withLinkCredentials(chosen *networkpolicy.JobNetworkPolicyOverride, credentials *url.Userinfo, settingsHeaders []networkpolicy.HTTPHeader) *networkpolicy.JobNetworkPolicyOverride {
	name := credentials.Username()
	password, _ := credentials.Password()
	if name == "" && password == "" {
		return chosen
	}
	result := networkpolicy.JobNetworkPolicyOverride{}
	if chosen != nil {
		result = *chosen
	}
	headers := settingsHeaders
	if result.HTTPHeaders != nil {
		headers = *result.HTTPHeaders
	}
	kept := make([]networkpolicy.HTTPHeader, 0, len(headers)+1)
	for _, h := range headers {
		if strings.EqualFold(strings.TrimSpace(h.Name), "Authorization") {
			if result.HTTPHeaders != nil {
				return chosen
			}
			continue
		}
		kept = append(kept, h)
	}
	kept = append(kept, networkpolicy.HTTPHeader{
		Name:      "Authorization",
		Value:     "Basic " + base64.StdEncoding.EncodeToString([]byte(name+":"+password)),
		Sensitive: true,
	})
	result.HTTPHeaders = &kept
	return &result
}
