// Package sharelink finds the file behind a link that was made for people. A share link of Google Drive opens a web page with
// a preview; a download program needs the address of the file itself.
package sharelink

import (
	"net/url"
	"regexp"
	"strings"
)

const driveFiles = "drive.usercontent.google.com"

// driveIDRe matches the ID that Google Drive gives a file.
var driveIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{10,}$`)

// Address returns the address of the file that source shares. Any other link comes back unchanged.
func Address(source string) string {
	u, id := driveFile(source)
	if id == "" {
		return source
	}
	// "confirm" answers the question whether a file that is too large for Google's virus scan is wanted anyway.
	address := "https://" + driveFiles + "/download?id=" + id + "&export=download&confirm=t"
	if key := u.Query().Get("resourcekey"); key != "" { // needed for some files that were shared before 2021
		address += "&resourcekey=" + url.QueryEscape(key)
	}
	return address
}

// IsDriveFile reports whether source leads to a single file on Google Drive.
func IsDriveFile(source string) bool {
	_, id := driveFile(source)
	return id != ""
}

// Problem says why nothing can be downloaded from a share link, or "".
func Problem(source string) string {
	u, parts := parse(source)
	if u == nil {
		return ""
	}
	switch u.Hostname() {
	case "drive.google.com":
		if len(parts) > 1 && parts[len(parts)-2] == "folders" || len(parts) > 0 && parts[0] == "folderview" {
			return "This link leads to a folder on Google Drive. GoDownloader can only load single files: open the folder in your browser and copy the link of each file."
		}
	case "docs.google.com":
		if len(parts) > 2 && parts[1] == "d" && (parts[0] == "document" || parts[0] == "spreadsheets" || parts[0] == "presentation") {
			if len(parts) == 3 || parts[3] == "edit" || parts[3] == "view" || parts[3] == "preview" {
				return "This is a Google document, not a file. Open it in your browser and use File > Download."
			}
		}
	}
	return ""
}

func driveFile(source string) (*url.URL, string) {
	u, parts := parse(source)
	if u == nil {
		return nil, ""
	}
	id := ""
	switch u.Hostname() {
	case "drive.google.com", "docs.google.com":
		switch {
		case len(parts) > 2 && parts[0] == "file" && parts[1] == "d":
			id = parts[2]
		case len(parts) == 1 && (parts[0] == "uc" || parts[0] == "open"):
			id = u.Query().Get("id")
		}
	case driveFiles:
		if len(parts) == 1 && (parts[0] == "download" || parts[0] == "uc") {
			id = u.Query().Get("id")
		}
	}
	if !driveIDRe.MatchString(id) {
		return nil, ""
	}
	return u, id
}

// parse splits the path of a web address. It leaves out which of several accounts (/u/1) or which company (/a/example.com)
// the link was copied from.
func parse(source string) (*url.URL, []string) {
	u, err := url.Parse(strings.TrimSpace(source))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, nil
	}
	u.Host = strings.ToLower(u.Host)
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "u" && len(parts[i+1]) <= 2 || i == 0 && parts[i] == "a" {
			parts = append(parts[:i:i], parts[i+2:]...)
			i--
		}
	}
	return u, parts
}
