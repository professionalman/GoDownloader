package job

import (
	"encoding/base64"
	"net/url"
	"strings"

	"downloader/internal/networkpolicy"
	"downloader/internal/sharelink"
)

const linkPasswordNotStorable = "The link contains a password, but secure storage is not available on this PC. Remove the password from the link."

// parseLink checks the link of a file on the web or on an FTP server.
func parseLink(link string) (*url.URL, error) {
	u, err := url.ParseRequestURI(link)
	if err != nil {
		// The reason would repeat the link, which can contain a password.
		return nil, &AppError{Code: ErrInvalidURL, Message: "The link is not valid. Check it and try again."}
	}
	switch u.Scheme {
	case "http", "https":
	case "ftp", "ftps":
		if u.Path == "" || strings.HasSuffix(u.Path, "/") {
			return nil, &AppError{Code: ErrInvalidURL, Message: "This link leads to a folder, not to a file."}
		}
	default:
		return nil, &AppError{Code: ErrInvalidURL, Message: "GoDownloader can download only web addresses (http and https), FTP addresses (ftp and ftps) and magnet links."}
	}
	if isTorrentFileLink(link, u) {
		return nil, &AppError{Code: ErrInvalidURL, Message: "This link points to a .torrent file. Download the file in your browser, then add it with the paperclip button next to the link box."}
	}
	if problem := sharelink.Problem(link); problem != "" {
		return nil, &AppError{Code: ErrInvalidURL, Message: problem}
	}
	return u, nil
}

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

// signInOf returns the Authorization for the user name and password of a link, or "" when it has none.
func signInOf(u *url.URL) string {
	password, _ := u.User.Password()
	if u.User.Username() == "" && password == "" {
		return ""
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+password))
}

// withSignIn returns the choices for a new job, extended by the sign-in of its link. An Authorization header that the user
// entered for the job wins; the link wins over one from Settings. The sign-in is stored encrypted and never sent to another
// server.
func withSignIn(chosen *networkpolicy.JobNetworkPolicyOverride, signIn string) *networkpolicy.JobNetworkPolicyOverride {
	result := networkpolicy.JobNetworkPolicyOverride{}
	if chosen != nil {
		result = *chosen
	}
	if result.HTTPHeaders != nil {
		for _, h := range *result.HTTPHeaders {
			if strings.EqualFold(strings.TrimSpace(h.Name), "Authorization") {
				return chosen
			}
		}
	}
	result.SignIn = signIn
	return &result
}
