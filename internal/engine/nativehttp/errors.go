package nativehttp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"downloader/internal/osfile"
	"downloader/internal/proxydial"
	"downloader/internal/sharelink"
)

// maxRetryAfter is the longest pause a server can ask for (Retry-After) that a download waits for by itself.
const maxRetryAfter = 5 * time.Minute

// transferError is a classified failure: retryable failures are retried (resuming where possible), the others fail
// the Job immediately with Msg as the user-facing reason.
type transferError struct {
	Msg       string
	Retryable bool
	Err       error

	// Connectivity: the way to the server failed, not the server. A download that already received data waits for it.
	Connectivity bool
	// Local: the problem is on this computer (its disk), so another connection cannot avoid it.
	Local bool
	// RetryAfter is how long the server asked to wait before the next request.
	RetryAfter time.Duration
}

func (e *transferError) Error() string {
	if e.Err != nil {
		return e.Msg + ": " + e.Err.Error()
	}
	return e.Msg
}

func (e *transferError) Unwrap() error { return e.Err }

// brokenConnection is the failure of a connection while it was receiving data.
type brokenConnection struct{ error }

func (b brokenConnection) Unwrap() error { return b.error }

func permanent(msg string, err error) error { return &transferError{Msg: msg, Err: err} }
func retryable(msg string, err error) error {
	return &transferError{Msg: msg, Retryable: true, Err: err}
}
func connectivity(msg string, err error) error {
	return &transferError{Msg: msg, Retryable: true, Connectivity: true, Err: err}
}

// errRestart asks the transfer loop to discard the staged bytes and start again from offset 0, because the server
// no longer serves the same file or does not honour the range (no retry attempt is consumed).
var errRestart = errors.New("restart from the beginning")

// errMore means the server sent a part of the rest in full: the next request asks for what follows.
var errMore = errors.New("the server sent only a part of the rest")

var (
	errWebPage     = permanent("The server sent a web page instead of the file. The link may have expired or may need you to sign in.", nil)
	errDrivePage   = permanent("Google Drive did not give out the file. It may not be shared with \"Anyone with the link\", or too many people have downloaded it lately. In that case try again tomorrow.", nil)
	errProxySignIn = permanent("The proxy asks for a user name and password (407). Check Settings > Network.", nil)
)

// pageError explains a web page that came instead of the file.
func pageError(source string) error {
	if sharelink.IsDriveFile(source) {
		return errDrivePage
	}
	return errWebPage
}

var (
	errTooManyRedirects  = errors.New("too many redirects")
	errRedirectScheme    = errors.New("redirect to an address that is not http, https, ftp or ftps")
	errProxyNeedsSignIn  = proxydial.ErrNeedsSignIn
	errProxyRefusedRoute = proxydial.ErrRefused
)

// httpStatusError classifies an unexpected HTTP status.
func httpStatusError(code int, header http.Header) error {
	switch {
	case code == http.StatusNotFound || code == http.StatusGone:
		return permanent(fmt.Sprintf("The file was not found on the server (%d).", code), nil)
	case code == http.StatusUnauthorized:
		return permanent("The server asks for a sign-in (401). Open the link in your browser and copy a fresh download link, or add the user name and password to the link.", nil)
	case code == http.StatusProxyAuthRequired:
		return errProxySignIn
	case code == http.StatusForbidden:
		return permanent("The server refused access to the file (403). The link may have expired or may need a sign-in.", nil)
	case code == http.StatusRequestTimeout || code == http.StatusTooManyRequests:
		return &transferError{Msg: fmt.Sprintf("The server asked to try again later (%d).", code), Retryable: true, RetryAfter: retryAfter(header, time.Now())}
	case code >= 500:
		return &transferError{Msg: fmt.Sprintf("The server reported an error (%d).", code), Retryable: true, RetryAfter: retryAfter(header, time.Now())}
	default:
		return permanent(fmt.Sprintf("The server sent an unexpected response (HTTP %d).", code), nil)
	}
}

// retryAfter reads the Retry-After header: a number of seconds or a date.
func retryAfter(header http.Header, now time.Time) time.Duration {
	const longest = 30 * 24 * time.Hour
	v := strings.TrimSpace(header.Get("Retry-After"))
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.Duration(min(max(secs, 0), int64(longest/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil {
		return min(max(at.Sub(now), 0), longest)
	}
	return 0
}

// waitUntil is the message for a pause that is too long to wait for.
func waitUntil(at, now time.Time) string {
	when := at.Format("15:04")
	if at.YearDay() != now.YearDay() || at.Year() != now.Year() {
		when = at.Format("15:04 on 2 January")
	}
	return "The server asks to wait until " + when + ". Press Retry then."
}

// networkError classifies a transport error.
func networkError(err error) error {
	var known *transferError
	if errors.As(err, &known) {
		return known // from FTP
	}
	switch {
	case errors.Is(err, errTooManyRedirects):
		return permanent("Too many redirects.", nil)
	case errors.Is(err, errRedirectScheme):
		return permanent("The link leads to an address that is not a web address.", nil)
	case errors.Is(err, errProxyNeedsSignIn):
		return errProxySignIn
	case errors.Is(err, errProxyRefusedRoute):
		return retryable("The proxy could not reach the server.", err)
	case errors.Is(err, io.ErrUnexpectedEOF):
		return retryable("The connection was closed before the download finished.", err)
	}
	// A wrong certificate does not go away by itself. But a download that already received data had the right one: then
	// the network is a different one now (a hotel or café that wants a sign-in).
	if msg := certificateProblem(err); msg != "" {
		return &transferError{Msg: msg, Connectivity: true, Err: err}
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "proxyconnect" {
		return connectivity("The proxy could not be reached.", err)
	}
	if op != nil && strings.HasPrefix(op.Op, "socks") && op.Err != nil && strings.Contains(op.Err.Error(), "authentication") {
		return permanent("The proxy did not accept the user name and password. Check Settings > Network.", err)
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		// "Not found" is also the answer shortly after Windows started or a laptop woke up, so it is tried again.
		return connectivity(fmt.Sprintf("The server %q could not be found. Check the link and your internet connection.", dns.Name), err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return connectivity("The connection timed out.", err)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return connectivity("The connection timed out.", err)
	}
	if isConnRefused(err) {
		return retryable("The server refused the connection.", err) // it was reached: this is not the network
	}
	if isConnLost(err) {
		return connectivity("The network connection was lost.", err)
	}
	if op != nil && strings.HasPrefix(op.Op, "socks") {
		return retryable("The proxy could not reach the server.", err)
	}
	return retryable("A network problem occurred.", err)
}

// certificateProblem describes why the server's certificate was rejected ("" when it was not).
func certificateProblem(err error) string {
	var verify *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	var host x509.HostnameError
	var invalid x509.CertificateInvalidError
	switch {
	case errors.As(err, &host):
		return "The server's security certificate belongs to a different address."
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "The server's security certificate has expired or is not valid yet. Check the date and time of this PC."
	case errors.As(err, &unknown):
		return "The server's security certificate is not trusted by this PC."
	case errors.As(err, &invalid), errors.As(err, &verify):
		return "The server's security certificate could not be verified."
	}
	return ""
}

// fileError classifies a local file-system failure.
func fileError(op string, err error) error {
	msg := fmt.Sprintf("The download file could not be %s.", op)
	if osfile.IsDiskFull(err) {
		msg = "Not enough disk space is available."
	}
	return &transferError{Msg: msg, Local: true, Err: err}
}
