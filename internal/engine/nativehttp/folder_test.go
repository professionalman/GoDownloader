package nativehttp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// The proxy takes the place of Google: it answers the CONNECT with a status, which is enough to see that the setting
// is used. The pages themselves are read through a transport that leads to the test server.
func TestListFolderUsesTheProxyOfTheSettings(t *testing.T) {
	var asked atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.Method + " " + r.Host)
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	u, _ := url.Parse(proxy.URL)
	port, _ := strconv.Atoi(u.Port())
	e, _ := testEngine()
	_, err := e.ListFolder(context.Background(), &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
		Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolHTTP, Host: u.Hostname(), Port: port},
	}}, "https://drive.google.com/drive/folders/"+strings.Repeat("a", 30))
	var appErr *job.AppError
	if !errors.As(err, &appErr) || !strings.Contains(appErr.Message, "407") || asked.Load() != "CONNECT drive.google.com:443" {
		t.Fatalf("%v, asked %v", err, asked.Load())
	}
}

func TestFolderPage(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, "page")
	}))
	defer srv.Close()
	s, err := newRequestSettings(&networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.client.CloseIdleConnections()
	if page, err := s.page(context.Background(), srv.URL); err != nil || page != "page" {
		t.Fatalf("%q, %v", page, err)
	}
	for code, want := range map[int]string{404: "not found", 403: "Anyone with the link", 429: "later", 500: "error"} {
		status = code
		_, err := s.page(context.Background(), srv.URL)
		var failure *transferError
		if !errors.As(err, &failure) || !strings.Contains(failure.Msg, want) || failure.Retryable != (code >= 429) {
			t.Errorf("%d: %v", code, err)
		}
	}
}

func TestListFolderTriesAgain(t *testing.T) {
	defer func(wait time.Duration) { folderRetryWait = wait }(folderRetryWait)
	folderRetryWait = time.Millisecond
	var connects atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		connects.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	u, _ := url.Parse(proxy.URL)
	defer func(p func(*http.Request) (*url.URL, error)) { systemProxy = p }(systemProxy)
	systemProxy = http.ProxyURL(u)
	e, _ := testEngine()
	if _, err := e.ListFolder(context.Background(), nil, "https://drive.google.com/drive/folders/"+strings.Repeat("a", 30)); err == nil || connects.Load() != folderAttempts {
		t.Fatalf("%v after %d attempts", err, connects.Load())
	}
}
