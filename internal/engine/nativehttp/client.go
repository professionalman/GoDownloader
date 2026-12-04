package nativehttp

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"downloader/internal/networkpolicy"
)

const (
	defaultConnectTimeout = 30 * time.Second
	defaultStallTimeout   = 60 * time.Second
	maxRedirects          = 10
)

// requestSettings is what one transfer needs from the Job's network policy.
type requestSettings struct {
	client       *http.Client
	userAgent    string
	headers      http.Header
	sensitive    map[string]bool // canonical header names never forwarded to another host on redirect
	stallTimeout time.Duration
}

// newRequestSettings builds the HTTP client for one transfer from its runtime network policy.
func newRequestSettings(runtime *networkpolicy.RuntimePolicy) (*requestSettings, error) {
	p := networkpolicy.JobNetworkPolicy{}
	if runtime != nil {
		p = runtime.Policy
	}
	connect := defaultConnectTimeout
	if p.TimeoutPolicy.ConnectTimeoutSeconds > 0 {
		connect = time.Duration(p.TimeoutPolicy.ConnectTimeoutSeconds) * time.Second
	}
	stall := defaultStallTimeout
	if p.TimeoutPolicy.RequestTimeoutSeconds > 0 {
		stall = time.Duration(p.TimeoutPolicy.RequestTimeoutSeconds) * time.Second
	}

	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   connect,
		ResponseHeaderTimeout: stall,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
		// Byte offsets must refer to the file itself, never to a transparently decompressed stream.
		DisableCompression: true,
	}
	proxy, err := proxyFunc(p.Proxy, runtime)
	if err != nil {
		return nil, err
	}
	transport.Proxy = proxy

	s := &requestSettings{
		userAgent:    p.UserAgent,
		headers:      http.Header{},
		sensitive:    map[string]bool{},
		stallTimeout: stall,
	}
	for _, h := range p.HTTPHeaders {
		value := h.Value
		if h.Sensitive && runtime != nil {
			value = runtime.HeaderValues[strings.ToLower(h.Name)]
		}
		if h.Name == "" || value == "" {
			continue
		}
		s.headers.Set(h.Name, value)
		if h.Sensitive {
			s.sensitive[http.CanonicalHeaderKey(h.Name)] = true
		}
	}
	s.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errTooManyRedirects
			}
			// Sensitive custom headers belong to the original host only (net/http already drops Authorization and
			// Cookie on cross-host redirects, but not arbitrary headers).
			if !strings.EqualFold(req.URL.Hostname(), via[0].URL.Hostname()) {
				for name := range s.sensitive {
					req.Header.Del(name)
				}
			}
			return nil
		},
	}
	return s, nil
}

var errTooManyRedirects = errors.New("too many redirects")

func proxyFunc(pp networkpolicy.ProxyPolicy, runtime *networkpolicy.RuntimePolicy) (func(*http.Request) (*url.URL, error), error) {
	switch pp.Mode {
	case networkpolicy.ProxyModeDisabled:
		return nil, nil
	case networkpolicy.ProxyModeCustom:
		scheme := string(pp.Protocol)
		if scheme == "" {
			scheme = string(networkpolicy.ProxyProtocolHTTP)
		}
		switch networkpolicy.ProxyProtocol(scheme) {
		case networkpolicy.ProxyProtocolHTTP, networkpolicy.ProxyProtocolHTTPS, networkpolicy.ProxyProtocolSOCKS5:
		default:
			return nil, fmt.Errorf("unsupported proxy protocol %q", scheme)
		}
		if pp.Host == "" || pp.Port <= 0 {
			return nil, errors.New("custom proxy needs a host and port")
		}
		u := &url.URL{Scheme: scheme, Host: net.JoinHostPort(pp.Host, strconv.Itoa(pp.Port))}
		if pp.Username != "" {
			password := ""
			if runtime != nil {
				password = runtime.ProxyPassword
			}
			u.User = url.UserPassword(pp.Username, password)
		}
		noProxy := pp.NoProxy
		return func(req *http.Request) (*url.URL, error) {
			if bypassProxy(req.URL.Hostname(), noProxy) {
				return nil, nil
			}
			return u, nil
		}, nil
	default: // system / unset: the standard environment variables (HTTP_PROXY, HTTPS_PROXY, NO_PROXY)
		return http.ProxyFromEnvironment, nil
	}
}

// bypassProxy reports whether host matches a NoProxy entry ("example.com" also matches its subdomains,
// ".example.com" only subdomains, "*" everything).
func bypassProxy(host string, noProxy []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, entry := range noProxy {
		e := strings.ToLower(strings.TrimSpace(entry))
		switch {
		case e == "":
		case e == "*":
			return true
		case strings.HasPrefix(e, "."):
			if strings.HasSuffix(host, e) {
				return true
			}
		case host == e || strings.HasSuffix(host, "."+e):
			return true
		}
	}
	return false
}
