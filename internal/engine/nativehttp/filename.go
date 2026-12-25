package nativehttp

import (
	"bytes"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"downloader/internal/sharelink"
)

const (
	partSuffix      = ".part"
	defaultFileName = "download"
	maxNameBytes    = 200 // leaves room for the .part suffix and a Windows directory prefix
)

// fileNameFor picks the output file name: the server's Content-Disposition file name when present, otherwise the last
// path segment of the final (post-redirect) address or of the original link, otherwise "download". The result is always
// a single, safe path element: no directories, no reserved Windows names or characters, no trailing dots or spaces. A
// name without a usable extension gets the one that belongs to contentType, so that Windows can open the file.
func fileNameFor(h http.Header, contentType string, final *url.URL, source string) string {
	name := sanitizeFileName(dispositionName(h.Get("Content-Disposition")))
	if name == "" {
		candidates := []string{urlFileName(final)}
		if u, err := url.Parse(source); err == nil {
			candidates = append(candidates, urlFileName(u))
		}
		for _, c := range candidates {
			if c != "" && hasFileExtension(c) {
				name = c // "setup.zip" beats the "download.php" that delivered it
				break
			}
			if name == "" {
				name = c
			}
		}
	}
	if name == "" {
		name = defaultFileName
	}
	if !hasFileExtension(name) && !isVolume(name) {
		if ext := extensionFor(contentType); ext != "" {
			if e := strings.ToLower(path.Ext(name)); scriptExtensions[e] {
				name = name[:len(name)-len(e)]
			}
			name = sanitizeFileName(name + ext)
		}
	}
	return name
}

func urlFileName(u *url.URL) string {
	if u == nil {
		return ""
	}
	return sanitizeFileName(validUTF8(path.Base(u.Path)))
}

// validUTF8 returns name, read as Latin-1 when it is not UTF-8 (old servers).
func validUTF8(name string) string {
	if utf8.ValidString(name) {
		return name
	}
	runes := make([]rune, len(name))
	for i := range len(name) {
		runes[i] = rune(name[i])
	}
	return string(runes)
}

// dispositionName returns the file name of a Content-Disposition header, also when the header is malformed in one of
// the usual ways: spaces without quotes, raw non-ASCII letters, no "attachment", or e-mail style encoded words.
func dispositionName(v string) string {
	if v == "" {
		return ""
	}
	if _, params, err := mime.ParseMediaType(v); err == nil && params["filename"] != "" {
		if strings.Contains(asciiLower(v), "filename*") {
			return validUTF8(params["filename"]) // decoded already
		}
		return plainName(params["filename"])
	}
	charset, rest, _ := strings.Cut(looseParam(v, "filename*"), "'")
	if strings.EqualFold(charset, "utf-8") || strings.EqualFold(charset, "iso-8859-1") {
		if _, encoded, ok := strings.Cut(rest, "'"); ok {
			if decoded, err := url.PathUnescape(encoded); err == nil {
				return validUTF8(decoded)
			}
		}
	}
	return plainName(looseParam(v, "filename"))
}

// plainName decodes what servers put into a plain file name although only "filename*" allows it. Browsers do the same.
func plainName(name string) string {
	if decoded, err := url.PathUnescape(name); err == nil && utf8.ValidString(decoded) {
		name = decoded
	}
	if strings.Contains(name, "=?") {
		if decoded, err := new(mime.WordDecoder).DecodeHeader(name); err == nil {
			name = decoded
		}
	}
	return validUTF8(name)
}

// asciiLower keeps the length of v, unlike strings.ToLower, so that positions in the result are positions in v.
func asciiLower(v string) string {
	b := []byte(v)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// looseParam finds key=value in a malformed header. The value is quoted, or ends at the next semicolon.
func looseParam(v, key string) string {
	lower := asciiLower(v)
	for from := 0; ; {
		i := strings.Index(lower[from:], key)
		if i < 0 {
			return ""
		}
		i += from
		from = i + len(key)
		if i > 0 && !strings.ContainsRune("; \t", rune(v[i-1])) {
			continue // part of another word
		}
		rest := strings.TrimLeft(v[from:], " \t")
		if !strings.HasPrefix(rest, "=") {
			continue // "filename*" when looking for "filename"
		}
		rest = strings.TrimLeft(rest[1:], " \t")
		if quoted, ok := strings.CutPrefix(rest, `"`); ok {
			if end := strings.IndexByte(quoted, '"'); end >= 0 {
				return quoted[:end]
			}
			return quoted
		}
		value, _, _ := strings.Cut(rest, ";")
		return strings.TrimSpace(value)
	}
}

// scriptExtensions belong to programs on a server that deliver files, not to the files.
var scriptExtensions = map[string]bool{
	".php": true, ".asp": true, ".aspx": true, ".ashx": true, ".jsp": true, ".do": true, ".cgi": true, ".action": true,
}

// hasFileExtension reports whether name ends in something that names a file type ("v1.2" does not).
func hasFileExtension(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	if len(ext) < 2 || len(ext) > 12 || ext == strings.ToLower(name) || scriptExtensions[ext] {
		return false
	}
	letter := false
	for _, r := range ext[1:] {
		switch {
		case r >= 'a' && r <= 'z':
			letter = true
		case r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return letter
}

// isVolume reports whether name is a part of a split file ("backup.7z.001").
func isVolume(name string) bool {
	number := path.Ext(name)
	return len(number) > 1 && strings.Trim(number[1:], "0123456789") == "" &&
		fileLinkExtensions[strings.ToLower(path.Ext(strings.TrimSuffix(name, number)))]
}

// extensionFor maps the content types that say what a file is. General types (application/octet-stream, text/plain) say
// nothing useful. The list is fixed: the Windows registry differs from PC to PC.
func extensionFor(contentType string) string {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	return extensionsByType[mediaType]
}

var extensionsByType = map[string]string{
	"application/pdf": ".pdf", "application/epub+zip": ".epub", "application/json": ".json", "application/rtf": ".rtf",
	"text/html": ".html", "application/xhtml+xml": ".html", "text/csv": ".csv",
	"application/zip": ".zip", "application/x-zip-compressed": ".zip", "application/x-7z-compressed": ".7z",
	"application/vnd.rar": ".rar", "application/x-rar-compressed": ".rar", "application/gzip": ".gz", "application/x-gzip": ".gz",
	"application/x-tar": ".tar", "application/x-bzip2": ".bz2", "application/x-xz": ".xz", "application/zstd": ".zst",
	"application/x-msdownload": ".exe", "application/vnd.microsoft.portable-executable": ".exe", "application/x-msi": ".msi",
	"application/vnd.android.package-archive": ".apk", "application/x-iso9660-image": ".iso", "application/x-apple-diskimage": ".dmg",
	"application/msword": ".doc", "application/vnd.ms-excel": ".xls", "application/vnd.ms-powerpoint": ".ppt",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   ".docx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
	"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif", "image/webp": ".webp", "image/avif": ".avif",
	"image/svg+xml": ".svg", "image/bmp": ".bmp", "image/tiff": ".tif",
	"audio/mpeg": ".mp3", "audio/mp4": ".m4a", "audio/flac": ".flac", "audio/ogg": ".ogg", "audio/wav": ".wav", "audio/x-wav": ".wav",
	"video/mp4": ".mp4", "video/webm": ".webm", "video/x-matroska": ".mkv", "video/quicktime": ".mov", "video/x-msvideo": ".avi",
}

// fileLinkExtensions are the endings of links that clearly lead to a file and not to a page.
var fileLinkExtensions = func() map[string]bool {
	m := map[string]bool{}
	for _, ext := range strings.Fields(`
		7z ace apk appimage appx appxbundle ar bin bz2 cab deb dmg exe gz img iso jar lz lz4 lzma msi msix msu nupkg pkg rar rpm run
		tar tbz tgz txz vhd vhdx vmdk wim xz z zip zst
		azw3 doc docx epub key mobi numbers odp ods odt pages pdf ppt pptx ps rtf xls xlsx
		aac ac3 aiff alac avi flac flv m2ts m4a m4b m4v mka mkv mov mp3 mp4 mpeg mpg oga ogg ogv opus ts wav webm wma wmv
		ai bmp gif heic heif ico jpeg jpg png psd raw svg tif tiff webp
		bak ckpt csv db gguf h5 npz onnx otf parquet safetensors sqlite ttf woff woff2`) {
		m["."+ext] = true
	}
	return m
}()

// contentTypeOf returns what kind of content resp carries. Servers often call a file "text/html" because nobody told
// them its type, so for that type the first bytes decide: a page is text. The body can still be read from its start. An
// error means that the connection broke before anything arrived.
func contentTypeOf(resp *http.Response, stall time.Duration) (string, error) {
	announced := resp.Header.Get("Content-Type")
	if !isPageType(announced) || resp.Header.Get("Content-Encoding") != "" {
		return announced, nil
	}
	body := resp.Body
	timer := time.AfterFunc(stall, func() { _ = body.Close() })
	head := make([]byte, 512)
	n, err := io.ReadFull(body, head) // with n > 0 an error comes back when the rest is read
	inTime := timer.Stop()
	switch {
	case n > 0 || err == io.EOF:
	case !inTime:
		return "", connectivity("The connection stalled (no data received).", err)
	default:
		return "", networkError(err)
	}
	head = head[:n]
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), body), body}
	if found := http.DetectContentType(head); !strings.HasPrefix(found, "text/") {
		return found, nil
	}
	if n > 0 && !looksLikePage(head) {
		return "text/plain", nil
	}
	return announced, nil
}

// looksLikePage reports whether text begins like HTML and not like another kind of text (CSV, a script, SVG, XML).
func looksLikePage(head []byte) bool {
	text := bytes.ToLower(bytes.TrimSpace(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf"))))
	if !bytes.HasPrefix(text, []byte("<")) {
		return false
	}
	return bytes.Contains(text, []byte("<html")) || bytes.Contains(text, []byte("<!doctype html")) ||
		!(bytes.HasPrefix(text, []byte("<?xml")) || bytes.Contains(text, []byte("<svg")))
}

// textFileExtensions are those of fileLinkExtensions whose files can be plain text.
var textFileExtensions = map[string]bool{
	".csv": true, ".svg": true, ".run": true, ".rtf": true, ".key": true, ".ps": true, ".ai": true, ".bak": true, ".ts": true,
}

func isPageType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && (mediaType == "text/html" || mediaType == "application/xhtml+xml")
}

// unexpectedPage reports whether the server answered with a web page where a file is expected: a sign-in form, a
// notice that the link expired, the start page of a hotel network. Saved under the file's name it would look like a
// finished download. started is the name of a download that is being continued ("" for a new one).
func unexpectedPage(contentType string, h http.Header, source, started string) bool {
	page := isPageType(contentType)
	if !page && !(isPageType(h.Get("Content-Type")) && strings.HasPrefix(contentType, "text/")) {
		return false
	}
	if disposition := h.Get("Content-Disposition"); dispositionName(disposition) != "" || strings.HasPrefix(asciiLower(strings.TrimSpace(disposition)), "attachment") {
		return false // the server says itself that it is a file
	}
	if sharelink.IsDriveFile(source) {
		return true // Google names every file that it sends
	}
	// Plain text that is called a page can be a notice ("Link expired") or a text file: the name decides.
	if started != "" {
		ext := strings.ToLower(path.Ext(started))
		if ext == ".html" || ext == ".htm" || ext == ".xhtml" || ext == ".shtml" {
			return false
		}
		return page || !hasFileExtension(started) || (fileLinkExtensions[ext] && !textFileExtensions[ext])
	}
	u, err := url.Parse(source)
	if err != nil {
		return false
	}
	ext := strings.ToLower(path.Ext(u.Path))
	return fileLinkExtensions[ext] && (page || !textFileExtensions[ext])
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
