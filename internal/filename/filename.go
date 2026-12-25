// Package filename makes names that come from the internet safe to use on the drive.
package filename

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxBytes       = 200 // leaves room for a suffix of the application and a Windows directory prefix
	maxFolderBytes = 80  // folders lie in each other, and many programs open no path of more than 260 characters
	maxFolders     = 20
)

var windowsReserved = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// Safe returns name reduced to a safe single path element, or "" when nothing usable remains.
func Safe(name string) string {
	// Only the last element: a server must never choose a directory.
	name = strings.ReplaceAll(name, "\\", "/")
	name = clean(name[strings.LastIndex(name, "/")+1:])
	if len(name) > maxBytes {
		ext := path.Ext(name)
		if len(ext) > 20 {
			ext = ""
		}
		name = cut(name, maxBytes-len(ext)) + ext
	}
	return name
}

// SafeFolder returns the name of a folder as a safe single path element, or "" when nothing usable remains.
func SafeFolder(name string) string {
	// A slash belongs to the name, for example "2024/25".
	name = clean(strings.NewReplacer("/", "_", "\\", "_").Replace(name))
	return strings.TrimRight(cut(name, maxFolderBytes), ". ")
}

// SafeFolders returns a relative path, its elements divided by "/", that cannot lead out of the folder it is used in.
func SafeFolders(folders string) string {
	var safe []string
	for _, folder := range strings.Split(folders, "/") {
		if folder = SafeFolder(folder); folder != "" && len(safe) < maxFolders {
			safe = append(safe, folder)
		}
	}
	return strings.Join(safe, "/")
}

func clean(name string) string {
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
	base, _, _ := strings.Cut(name, ".")
	if windowsReserved[strings.ToUpper(strings.TrimSpace(base))] {
		name = "_" + name
	}
	return name
}

func cut(name string, size int) string {
	if len(name) <= size {
		return name
	}
	for size > 0 && !utf8.RuneStart(name[size]) {
		size--
	}
	return name[:size]
}
