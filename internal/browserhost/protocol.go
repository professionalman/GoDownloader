// Package browserhost connects the browser extension with the running GoDownloader.
//
// The browser starts GoDownloader.exe as a "native messaging host" and gives it one message on its standard input (Host).
// The host passes it on through a named pipe to the running GoDownloader (Listen), which it starts when necessary.
// Integration tells the browsers where the host is.
package browserhost

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"downloader/extension"
)

// Origin is the only caller the host accepts.
const Origin = "chrome-extension://" + extension.ID + "/"

const (
	protocolVersion = 1
	maxMessageSize  = 64 << 10
	maxAddressSize  = 8 << 10
	maxNameSize     = 1 << 10 // Windows allows 255 characters
)

// Types of a Request.
const (
	TypePing = "ping"
	TypeAdd  = "add"
	// TypeTake asks GoDownloader to take over a download that the browser has begun, if it gets the same file. The browser
	// keeps the download unless the answer is OK.
	TypeTake = "take"
	// TypeDrop says that the browser keeps a download after all, because it did not get the answer in time.
	TypeDrop = "drop"
)

// What was clicked in the browser.
const (
	KindLink  = "link"
	KindMedia = "media"
	KindPage  = "page"
)

// Request is a message of the extension.
type Request struct {
	Version  int    `json:"v"`
	Type     string `json:"type"`
	URL      string `json:"url,omitempty"`
	Referrer string `json:"referrer,omitempty"` // the page the click was made on
	Kind     string `json:"kind,omitempty"`

	// Only for TypeTake, the ID also for TypeDrop.
	ID       string `json:"id,omitempty"`       // made by the extension for each download
	FinalURL string `json:"finalUrl,omitempty"` // where the redirects of URL led the browser
	Name     string `json:"name,omitempty"`     // of the file, as the browser would save it
	Size     int64  `json:"size,omitempty"`
	Until    int64  `json:"until,omitempty"` // milliseconds since 1970: after this, the download must not be taken
}

// Deadline is the time after which the download of a TypeTake must not be taken any more.
func (r Request) Deadline() time.Time { return time.UnixMilli(r.Until) }

// Response is the answer to a Request. Error is a text for the user.
type Response struct {
	OK      bool   `json:"ok"`
	App     string `json:"app,omitempty"`     // version of GoDownloader
	Running bool   `json:"running,omitempty"` // whether GoDownloader is open, or only installed
	Error   string `json:"error,omitempty"`
}

func failure(text string) Response { return Response{Error: text} }

var (
	errNotUnderstood  = errors.New("The browser extension and GoDownloader do not fit together. Update GoDownloader, then restart the browser.")
	errAddressMissing = errors.New("The address to download is missing.")
	errAddressTooLong = errors.New("This address is too long for GoDownloader.")
	errAddressScheme  = errors.New("GoDownloader can download only web addresses (http and https), FTP addresses (ftp and ftps) and magnet links.")
	errAddressInvalid = errors.New("This address is not valid.")
)

// parseRequest reads and checks a message. The error is a text for the user.
func parseRequest(data []byte) (Request, error) {
	var req Request
	if json.Unmarshal(data, &req) != nil || req.Version != protocolVersion {
		return Request{}, errNotUnderstood
	}
	switch req.Type {
	case TypePing:
		return Request{Version: req.Version, Type: TypePing}, nil
	case TypeDrop:
		if !validID(req.ID) {
			return Request{}, errNotUnderstood
		}
		return Request{Version: req.Version, Type: TypeDrop, ID: req.ID}, nil
	case TypeTake:
		if !validID(req.ID) || req.Size <= 0 || req.Until <= 0 {
			return Request{}, errNotUnderstood
		}
		req.Kind = KindMedia // only from the web
		if checkAddress(req.FinalURL, req.Kind) != nil {
			req.FinalURL = ""
		}
		if len(req.Name) > maxNameSize {
			req.Name = ""
		}
	case TypeAdd:
	default:
		return Request{}, errNotUnderstood
	}
	if req.Kind != KindLink && req.Kind != KindMedia && req.Kind != KindPage {
		return Request{}, errNotUnderstood
	}
	req.URL = strings.TrimSpace(req.URL)
	if err := checkAddress(req.URL, req.Kind); err != nil {
		return Request{}, err
	}
	req.Referrer = cleanReferrer(req.Referrer)
	return req, nil
}

func validID(id string) bool { return id != "" && len(id) <= 64 }

func checkAddress(address, kind string) error {
	switch {
	case address == "":
		return errAddressMissing
	case len(address) > maxAddressSize:
		return errAddressTooLong
	case !utf8.ValidString(address) || strings.ContainsFunc(address, unicode.IsControl):
		return errAddressInvalid
	}
	if len(address) >= len("magnet:") && strings.EqualFold(address[:len("magnet:")], "magnet:") {
		if kind != KindLink {
			return errAddressScheme
		}
	} else if u, err := url.Parse(address); err != nil {
		return errAddressInvalid
	} else if !canDownload(u.Scheme, kind) {
		return errAddressScheme
	} else if u.Host == "" {
		return errAddressInvalid
	}
	return nil
}

// canDownload reports whether an address that begins with scheme can be what was clicked. Pages and media come from the web.
func canDownload(scheme, kind string) bool {
	switch scheme {
	case "http", "https":
		return true
	case "ftp", "ftps":
		return kind == KindLink
	}
	return false
}

// cleanReferrer returns the address of a page as a browser would pass it on: without a fragment, a user name and a
// password. Anything that is not the address of a web page becomes "": the download works without it.
func cleanReferrer(address string) string {
	if len(address) > maxAddressSize || strings.ContainsFunc(address, unicode.IsControl) {
		return ""
	}
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	u.User, u.Fragment, u.RawFragment = nil, "", ""
	return u.String()
}

var errMessageSize = errors.New("message is empty or too long")

// readMessage reads one message: its length as a 32-bit little-endian number, then as many bytes.
func readMessage(r io.Reader) ([]byte, error) {
	var size uint32
	if err := binary.Read(r, binary.LittleEndian, &size); err != nil {
		return nil, err
	}
	if size == 0 || size > maxMessageSize {
		return nil, errMessageSize
	}
	data := make([]byte, size)
	_, err := io.ReadFull(r, data)
	return data, err
}

// writeMessage writes length and content in one call.
func writeMessage(w io.Writer, message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if len(data) > maxMessageSize {
		return errMessageSize
	}
	_, err = w.Write(append(binary.LittleEndian.AppendUint32(nil, uint32(len(data))), data...))
	return err
}
