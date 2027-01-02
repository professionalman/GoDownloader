package nativehttp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"downloader/internal/networkpolicy"
)

func TestCheckOffer(t *testing.T) {
	const size = 5 << 20
	answer := func(w http.ResponseWriter, code int, headers ...string) {
		for i := 0; i < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(code)
	}
	length := strconv.Itoa(size)
	mux := http.NewServeMux()
	for path, handler := range map[string]http.HandlerFunc{
		"/ranges": func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "bytes=0-0" {
				t.Errorf("asked for %q", r.Header.Get("Range"))
			}
			answer(w, 206, "Content-Range", "bytes 0-0/"+length, "Content-Type", "application/zip")
			_, _ = io.WriteString(w, "a")
		},
		"/whole":   func(w http.ResponseWriter, _ *http.Request) { answer(w, 200, "Content-Length", length) },
		"/chunked": func(w http.ResponseWriter, _ *http.Request) { answer(w, 200); w.(http.Flusher).Flush() },
		"/unknown": func(w http.ResponseWriter, _ *http.Request) { answer(w, 206, "Content-Range", "bytes 0-0/*") },
		"/middle":  func(w http.ResponseWriter, _ *http.Request) { answer(w, 206, "Content-Range", "bytes 5-5/"+length) },
		"/other":   func(w http.ResponseWriter, _ *http.Request) { answer(w, 206, "Content-Range", "bytes 0-0/"+length+"1") },
		"/packed": func(w http.ResponseWriter, _ *http.Request) {
			answer(w, 206, "Content-Range", "bytes 0-0/"+length, "Content-Encoding", "gzip")
		},
		"/page": func(w http.ResponseWriter, _ *http.Request) {
			answer(w, 206, "Content-Range", "bytes 0-0/"+length, "Content-Type", "text/html; charset=utf-8")
		},
		"/saved.html": func(w http.ResponseWriter, _ *http.Request) {
			answer(w, 206, "Content-Range", "bytes 0-0/"+length, "Content-Type", "text/html", "Content-Disposition", "attachment")
		},
		"/401":   func(w http.ResponseWriter, _ *http.Request) { answer(w, 401) },
		"/403":   func(w http.ResponseWriter, _ *http.Request) { answer(w, 403) },
		"/416":   func(w http.ResponseWriter, _ *http.Request) { answer(w, 416, "Content-Range", "bytes */"+length) },
		"/moved": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ranges", http.StatusFound) },
		"/login": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/page", http.StatusFound) },
	} {
		mux.HandleFunc(path, handler)
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()
	e, _ := testEngine()
	direct := &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled}}}
	for path, taken := range map[string]bool{
		"/ranges": true, "/whole": true, "/moved": true, "/saved.html": true,
		"/chunked": false, "/unknown": false, "/middle": false, "/other": false, "/packed": false, "/page": false,
		"/401": false, "/403": false, "/416": false, "/login": false, "/missing": false,
	} {
		if err := e.CheckOffer(t.Context(), direct, srv.URL+path, size); (err == nil) != taken {
			t.Errorf("%s: %v", path, err)
		}
	}

	// Through the proxy of the settings, like the download.
	asked := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- r.URL.String()
		answer(w, 206, "Content-Range", "bytes 0-0/"+length)
	}))
	defer proxy.Close()
	u, _ := url.Parse(proxy.URL)
	port, _ := strconv.Atoi(u.Port())
	throughProxy := &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
		Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolHTTP, Host: u.Hostname(), Port: port},
	}}
	if err := e.CheckOffer(t.Context(), throughProxy, "http://files.example/a.zip", size); err != nil || <-asked != "http://files.example/a.zip" {
		t.Errorf("through a proxy: %v", err)
	}
}

// A server that sends the whole file must not be read, and one that says nothing must not be waited for.
func TestCheckOfferIsShort(t *testing.T) {
	const size = 1 << 30
	sent := make(chan int, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/silent" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(size))
		n := 0
		for block := []byte(strings.Repeat("a", 64<<10)); n < size; n += len(block) {
			if _, err := w.Write(block); err != nil {
				break
			}
		}
		sent <- n
	}))
	defer srv.Close()
	e, _ := testEngine()
	direct := &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled}}}
	if err := e.CheckOffer(t.Context(), direct, srv.URL+"/large", size); err != nil {
		t.Fatal(err)
	}
	if n := <-sent; n > size/4 {
		t.Errorf("%d bytes were sent", n)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := e.CheckOffer(ctx, direct, srv.URL+"/silent", size); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a silent server: %v", err)
	}
}
