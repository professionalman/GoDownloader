package nativehttp

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"downloader/internal/networkpolicy"
	"downloader/internal/sharelink"
)

var (
	errOtherSize   = errors.New("the server does not offer a file of this size")
	errPageInstead = errors.New("the server sent a web page")
)

// CheckOffer returns nil when source surely leads to a file of size bytes for GoDownloader, which has no cookies of a
// browser. It asks for one byte and reads nothing but the headers.
func (e *Engine) CheckOffer(ctx context.Context, runtime *networkpolicy.RuntimePolicy, source string, size int64) error {
	s, err := newRequestSettings(runtime)
	if err != nil {
		return err
	}
	defer s.close()
	source = sharelink.Address(source)
	resp, err := s.get(ctx, source, source, "bytes=0-0", "")
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return networkError(err)
	}
	defer resp.Body.Close()
	offered := int64(unknownLength)
	switch resp.StatusCode {
	case http.StatusOK:
		offered = resp.ContentLength
	case http.StatusPartialContent:
		if start, _, total, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && start == 0 {
			offered = total
		}
	default:
		return httpStatusError(resp.StatusCode, resp.Header)
	}
	if encoding := resp.Header.Get("Content-Encoding"); offered != size || (encoding != "" && !strings.EqualFold(encoding, "identity")) {
		return errOtherSize
	}
	// Stricter than unexpectedPage: one byte does not show whether it really is a page.
	if isPageType(resp.Header.Get("Content-Type")) && !isAttachment(resp.Header) {
		return errPageInstead
	}
	return nil
}
