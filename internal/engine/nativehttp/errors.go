package nativehttp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"syscall"
)

// transferError is a classified failure: retryable failures are retried (resuming where possible), the others fail
// the Job immediately with Msg as the user-facing reason.
type transferError struct {
	Msg       string
	Retryable bool
	Err       error
}

func (e *transferError) Error() string {
	if e.Err != nil {
		return e.Msg + ": " + e.Err.Error()
	}
	return e.Msg
}

func (e *transferError) Unwrap() error { return e.Err }

func permanent(msg string, err error) error { return &transferError{Msg: msg, Err: err} }
func retryable(msg string, err error) error {
	return &transferError{Msg: msg, Retryable: true, Err: err}
}

// errRestart asks the transfer loop to discard the staged bytes and start again from offset 0, because the server
// no longer serves the same file or does not honour the range (no retry attempt is consumed).
var errRestart = errors.New("restart from the beginning")

// httpStatusError classifies an unexpected HTTP status.
func httpStatusError(code int) error {
	switch {
	case code == http.StatusNotFound || code == http.StatusGone:
		return permanent(fmt.Sprintf("The file was not found on the server (%d).", code), nil)
	case code == http.StatusUnauthorized || code == http.StatusProxyAuthRequired:
		return permanent(fmt.Sprintf("The server requires authorization (%d).", code), nil)
	case code == http.StatusForbidden:
		return permanent("The server refused access to the file (403).", nil)
	case code == http.StatusRequestTimeout || code == http.StatusTooManyRequests:
		return retryable(fmt.Sprintf("The server asked to try again later (%d).", code), nil)
	case code >= 500:
		return retryable(fmt.Sprintf("The server reported an error (%d).", code), nil)
	default:
		return permanent(fmt.Sprintf("The server sent an unexpected response (HTTP %d).", code), nil)
	}
}

// networkError classifies a transport error.
func networkError(err error) error {
	if errors.Is(err, errTooManyRedirects) {
		return permanent("Too many redirects.", nil)
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		if dns.IsNotFound {
			return permanent("The server name could not be resolved (DNS).", err)
		}
		return retryable("The server name could not be resolved (DNS).", err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return retryable("The connection timed out.", err)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return retryable("The connection timed out.", err)
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return retryable("The server refused the connection.", err)
	}
	return retryable("A network problem occurred.", err)
}

// fileError classifies a local file-system failure.
func fileError(op string, err error) error {
	if isDiskFull(err) {
		return permanent("Not enough disk space is available.", err)
	}
	return permanent(fmt.Sprintf("The download file could not be %s.", op), err)
}
