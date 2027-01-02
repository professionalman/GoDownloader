package browserhost

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestMessages_LengthAndLimit(t *testing.T) {
	var wire bytes.Buffer
	if err := writeMessage(&wire, Response{OK: true, App: "Grüße"}); err != nil {
		t.Fatal(err)
	}
	if size := binary.LittleEndian.Uint32(wire.Bytes()); int(size) != wire.Len()-4 {
		t.Fatalf("length %d for %d bytes", size, wire.Len()-4)
	}
	data, err := readMessage(&wire)
	if err != nil || string(data) != `{"ok":true,"app":"Grüße"}` {
		t.Fatalf("%s, %v", data, err)
	}

	frame := func(size uint32, content string) io.Reader {
		return io.MultiReader(bytes.NewReader(binary.LittleEndian.AppendUint32(nil, size)), strings.NewReader(content))
	}
	if data, err := readMessage(frame(maxMessageSize, strings.Repeat("a", maxMessageSize))); err != nil || len(data) != maxMessageSize {
		t.Fatalf("the longest message: %d bytes, %v", len(data), err)
	}
	for _, size := range []uint32{0, maxMessageSize + 1, 1 << 31} {
		if _, err := readMessage(frame(size, "{}")); !errors.Is(err, errMessageSize) {
			t.Errorf("length %d: %v", size, err)
		}
	}
	if _, err := readMessage(frame(10, "{}")); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a cut message: %v", err)
	}
}

func TestParseRequest(t *testing.T) {
	add := func(kind, address string) string {
		return `{"v":1,"type":"add","kind":"` + kind + `","url":"` + address + `"}`
	}
	for _, message := range []string{
		`{"v":1,"type":"ping"}`,
		add("link", "https://example.com/a.zip?x=1#part"),
		add("link", "ftp://example.com/a.zip"),
		add("link", "magnet:?xt=urn:btih:abc"),
		add("link", "MAGNET:?xt=urn:btih:abc"),
		add("media", "http://user:pass@example.com/film.mp4"),
		add("page", "https://example.com/watch"),
		add("link", "https://example.com/"+strings.Repeat("a", maxAddressSize-20)),
	} {
		if _, err := parseRequest([]byte(message)); err != nil {
			t.Errorf("%.80s: %v", message, err)
		}
	}
	for message, want := range map[string]error{
		``:                      errNotUnderstood,
		`[1]`:                   errNotUnderstood,
		`{"v":2,"type":"ping"}`: errNotUnderstood,
		`{"type":"ping"}`:       errNotUnderstood,
		`{"v":1,"type":"quit"}`: errNotUnderstood,
		`{"v":1,"type":"add","url":"https://example.com/"}`: errNotUnderstood,
		add("link", " "): errAddressMissing,
		add("link", "file:///C:/Windows/win.ini"):                               errAddressScheme,
		add("link", "javascript:alert(1)"):                                      errAddressScheme,
		add("media", "blob:https://example.com/"):                               errAddressScheme,
		add("page", "magnet:?xt=urn:btih:abc"):                                  errAddressScheme,
		add("media", "ftp://example.com/a.mp4"):                                 errAddressScheme,
		add("link", "ftp:a.zip"):                                                errAddressInvalid,
		add("link", "https:///a.zip"):                                           errAddressInvalid,
		add("link", `https://example.com/\r\nX: y`):                             errAddressInvalid,
		add("link", `https://example.com/\u0000`):                               errAddressInvalid,
		add("link", "https://example.com/"+strings.Repeat("a", maxAddressSize)): errAddressTooLong,
	} {
		if _, err := parseRequest([]byte(message)); err != want {
			t.Errorf("%.80s: %v, want %v", message, err, want)
		}
	}
}

func TestParseRequest_CleansTheReferrer(t *testing.T) {
	for referrer, want := range map[string]string{
		"https://user:pass@example.com/a?b=c#d":                      "https://example.com/a?b=c",
		"http://example.com":                                         "http://example.com",
		"chrome://extensions/":                                       "",
		"file:///C:/secret.html":                                     "",
		"https://example.com/" + strings.Repeat("a", maxAddressSize): "",
		"": "",
	} {
		req, err := parseRequest([]byte(`{"v":1,"type":"add","kind":"link","url":"https://example.com/f","referrer":"` + referrer + `"}`))
		if err != nil || req.Referrer != want {
			t.Errorf("%.60s: %q, %v", referrer, req.Referrer, err)
		}
	}
}

func TestParseRequest_Takeover(t *testing.T) {
	const good = `{"v":1,"type":"take","id":"a-1","url":"https://example.com/get","finalUrl":"https://cdn.example.com/a.zip","name":"a b.zip","size":5,"until":1000,"referrer":"https://me:x@example.com/#a"}`
	want := Request{
		Version: 1, Type: TypeTake, Kind: KindMedia, ID: "a-1", URL: "https://example.com/get", FinalURL: "https://cdn.example.com/a.zip",
		Name: "a b.zip", Size: 5, Until: 1000, Referrer: "https://example.com/",
	}
	if req, err := parseRequest([]byte(good)); err != nil || req != want || req.Deadline().UnixMilli() != 1000 {
		t.Fatalf("%+v, %v", req, err)
	}
	change := func(old, new string) []byte { return []byte(strings.Replace(good, old, new, 1)) }
	if req, err := parseRequest(change("https://cdn.example.com/a.zip", "file:///C:/a.zip")); err != nil || req.FinalURL != "" {
		t.Errorf("another last address: %+v, %v", req, err)
	}
	if req, err := parseRequest(change("a b.zip", strings.Repeat("a", maxNameSize+1))); err != nil || req.Name != "" {
		t.Errorf("a name that is too long: %d characters, %v", len(req.Name), err)
	}
	for _, message := range [][]byte{
		change(`"id":"a-1"`, `"id":""`), change("a-1", strings.Repeat("a", 65)), change(`"size":5`, `"size":0`), change(`"size":5`, `"size":-1`),
		change(`"size":5`, `"size":1.5`), change(`"until":1000,`, ``), change("https://example.com/get", "ftp://example.com/get"),
		change("https://example.com/get", "magnet:?xt=urn:btih:abc"), change("https://example.com/get", "blob:https://example.com/1"),
	} {
		if req, err := parseRequest(message); err == nil {
			t.Errorf("%s: %+v", message, req)
		}
	}
	if req, err := parseRequest([]byte(`{"v":1,"type":"drop","id":"a-1","url":"x"}`)); err != nil || req != (Request{Version: 1, Type: TypeDrop, ID: "a-1"}) {
		t.Errorf("drop: %+v, %v", req, err)
	}
	if _, err := parseRequest([]byte(`{"v":1,"type":"drop"}`)); err == nil {
		t.Error("drop without an ID")
	}
}
