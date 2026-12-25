package nativehttp

import (
	"net/http"
	"net/url"
	"os"
	"testing"
)

// The tests talk to servers on this PC. Asking Windows for the proxy of the network can take seconds for each
// connection, which would change the timing that some tests look at.
func TestMain(m *testing.M) {
	systemProxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	os.Exit(m.Run())
}
