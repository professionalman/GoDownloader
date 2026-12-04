package nativehttp

import (
	"mime"
	"net/url"
	"path"
	"strings"
	"unicode"
)

const (
	partSuffix      = ".part"
	defaultFileName = "download"
	maxNameBytes    = 200 // leaves room for the .part suffix and a Windows directory prefix
)

// fileNameFor picks the output file name: the server's Content-Disposition filename when present, otherwise the last
// path segment of the final (post-redirect) URL, otherwise "download". The result is always a single, safe path
// element: no directories, no reserved Windows names or characters, no trailing dots or spaces.
func fileNameFor(contentDisposition string, finalURL *url.URL) string {
	if contentDisposition != "" {
		if _, params, err := mime.ParseMediaType(contentDisposition); err == nil {
			if name := sanitizeFileName(params["filename"]); name != "" {
				return name
			}
		}
	}
	if finalURL != nil {
		if seg, err := url.PathUnescape(path.Base(finalURL.Path)); err == nil {
			if name := sanitizeFileName(seg); name != "" {
				return name
			}
		}
	}
	return defaultFileName
}

var windowsReserved = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// sanitizeFileName returns name reduced to a safe single path element, or "" when nothing usable remains.
func sanitizeFileName(name string) string {
	// Only the last element: a server must never choose a directory.
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 32 || r == 127 || unicode.Is(unicode.Cf, r):
			continue
		case strings.ContainsRune(`<>:"|?*`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	name = strings.TrimRight(strings.TrimSpace(b.String()), ". ")
	name = strings.TrimLeft(name, " ")
	if name == "" || name == "." || name == ".." {
		return ""
	}
	base := name
	if i := strings.Index(base, "."); i >= 0 {
		base = base[:i]
	}
	if windowsReserved[strings.ToUpper(strings.TrimSpace(base))] {
		name = "_" + name
	}
	if strings.HasSuffix(strings.ToLower(name), partSuffix) {
		name += "_" // never collide with our own staging suffix
	}
	if len(name) > maxNameBytes {
		ext := path.Ext(name)
		if len(ext) > 20 {
			ext = ""
		}
		cut := maxNameBytes - len(ext)
		for cut > 0 && !utf8RuneStart(name[cut]) {
			cut--
		}
		name = name[:cut] + ext
	}
	return name
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }
