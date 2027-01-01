package sysproxy

import (
	"net/url"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// readSystemProxy reads the current user's manual proxy from Internet Options; nil when none is enabled.
func readSystemProxy() *systemProxy {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer k.Close()
	if enabled, _, err := k.GetIntegerValue("ProxyEnable"); err != nil || enabled == 0 {
		return nil
	}
	server, _, _ := k.GetStringValue("ProxyServer")
	override, _, _ := k.GetStringValue("ProxyOverride")
	return parseWinINetProxy(server, override)
}

// --- Automatic proxy configuration (PAC script / WPAD) through WinHTTP -------------------------------------------

var (
	winhttp                                   = windows.NewLazySystemDLL("winhttp.dll")
	procWinHttpOpen                           = winhttp.NewProc("WinHttpOpen")
	procWinHttpCloseHandle                    = winhttp.NewProc("WinHttpCloseHandle")
	procWinHttpGetProxyForUrl                 = winhttp.NewProc("WinHttpGetProxyForUrl")
	procWinHttpGetIEProxyConfigForCurrentUser = winhttp.NewProc("WinHttpGetIEProxyConfigForCurrentUser")
	procGlobalFree                            = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalFree")
)

const (
	winhttpAccessTypeNoProxy    = 1
	winhttpAccessTypeNamedProxy = 3
	winhttpAutoproxyAutoDetect  = 0x1
	winhttpAutoproxyConfigURL   = 0x2
	winhttpAutoDetectTypeDHCP   = 0x1
	winhttpAutoDetectTypeDNSA   = 0x2
)

type winhttpIEProxyConfig struct {
	fAutoDetect       int32
	lpszAutoConfigURL *uint16
	lpszProxy         *uint16
	lpszProxyBypass   *uint16
}

type winhttpAutoProxyOptions struct {
	dwFlags                uint32
	dwAutoDetectFlags      uint32
	lpszAutoConfigURL      *uint16
	lpvReserved            uintptr
	dwReserved             uint32
	fAutoLogonIfChallenged int32
}

type winhttpProxyInfo struct {
	dwAccessType    uint32
	lpszProxy       *uint16
	lpszProxyBypass *uint16
}

func takeWinString(p *uint16) string {
	if p == nil {
		return ""
	}
	s := windows.UTF16PtrToString(p)
	procGlobalFree.Call(uintptr(unsafe.Pointer(p)))
	return s
}

// autoProxyConfig reports the current user's automatic proxy settings: the PAC script URL and whether automatic
// detection (WPAD) is on.
func autoProxyConfig() (pacURL string, autoDetect bool) {
	if procWinHttpGetIEProxyConfigForCurrentUser.Find() != nil {
		return "", false
	}
	var cfg winhttpIEProxyConfig
	if r, _, _ := procWinHttpGetIEProxyConfigForCurrentUser.Call(uintptr(unsafe.Pointer(&cfg))); r == 0 {
		return "", false
	}
	pacURL = takeWinString(cfg.lpszAutoConfigURL)
	takeWinString(cfg.lpszProxy)
	takeWinString(cfg.lpszProxyBypass)
	return pacURL, cfg.fAutoDetect != 0
}

// pacResolver evaluates a PAC script (or WPAD discovery) with WinHTTP for each URL.
type pacResolver struct {
	mu         sync.Mutex
	session    uintptr
	pacURL     string
	autoDetect bool
}

func newPACResolver(pacURL string, autoDetect bool) *pacResolver {
	if (pacURL == "" && !autoDetect) || procWinHttpOpen.Find() != nil || procWinHttpGetProxyForUrl.Find() != nil {
		return nil
	}
	agent, _ := windows.UTF16PtrFromString("GoDownloader")
	h, _, _ := procWinHttpOpen.Call(uintptr(unsafe.Pointer(agent)), winhttpAccessTypeNoProxy, 0, 0, 0)
	if h == 0 {
		return nil
	}
	return &pacResolver{session: h, pacURL: pacURL, autoDetect: autoDetect}
}

func (r *pacResolver) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session != 0 {
		procWinHttpCloseHandle.Call(r.session)
		r.session = 0
	}
}

// proxyFor returns the proxy the script chooses for u: (nil, true) for DIRECT, (proxy, true) for a proxy, and
// ok=false when the script could not be evaluated (the caller then falls back to the manual proxy).
func (r *pacResolver) proxyFor(u *url.URL) (proxy *url.URL, ok bool) {
	address := *u
	if address.Scheme == "ftps" {
		address.Scheme = "ftp" // Windows does not know the other one
	}
	target, err := windows.UTF16PtrFromString(address.String())
	if err != nil {
		return nil, false
	}
	opts := winhttpAutoProxyOptions{fAutoLogonIfChallenged: 1}
	if r.pacURL != "" {
		opts.dwFlags |= winhttpAutoproxyConfigURL
		opts.lpszAutoConfigURL, _ = windows.UTF16PtrFromString(r.pacURL)
	}
	if r.autoDetect {
		opts.dwFlags |= winhttpAutoproxyAutoDetect
		opts.dwAutoDetectFlags = winhttpAutoDetectTypeDHCP | winhttpAutoDetectTypeDNSA
	}
	var info winhttpProxyInfo
	r.mu.Lock()
	session := r.session
	ret := uintptr(0)
	if session != 0 {
		ret, _, _ = procWinHttpGetProxyForUrl.Call(session, uintptr(unsafe.Pointer(target)), uintptr(unsafe.Pointer(&opts)), uintptr(unsafe.Pointer(&info)))
	}
	r.mu.Unlock()
	if ret == 0 {
		return nil, false
	}
	list := takeWinString(info.lpszProxy)
	takeWinString(info.lpszProxyBypass)
	if info.dwAccessType != winhttpAccessTypeNamedProxy || strings.TrimSpace(list) == "" {
		return nil, true // DIRECT
	}
	return firstWinHTTPProxy(list, u), true
}

// firstWinHTTPProxy picks the first proxy of a WinHTTP proxy list ("host:port; host2:port" or per-scheme entries).
func firstWinHTTPProxy(list string, u *url.URL) *url.URL {
	entries := strings.FieldsFunc(list, func(r rune) bool { return r == ';' || r == ' ' || r == '\t' })
	if len(entries) == 0 {
		return nil
	}
	if strings.Contains(entries[0], "=") {
		if p := parseWinINetProxy(strings.Join(entries, ";"), ""); p != nil {
			proxy, _ := p.proxyFor(u)
			return proxy
		}
		return nil
	}
	addr := entries[0]
	for _, entry := range entries {
		if reachable(entry) {
			addr = entry
			break
		}
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	proxy, err := url.Parse(addr)
	if err != nil {
		return nil
	}
	return proxy
}

// The WinHTTP session is shared by all transfers and replaced only when the user's automatic configuration changes.
var pacShared struct {
	mu         sync.Mutex
	pacURL     string
	autoDetect bool
	resolver   *pacResolver
}

// automaticProxy returns a resolver for the user's automatic proxy configuration, or nil when none is set.
func automaticProxy() func(*url.URL) (*url.URL, bool) {
	pacURL, autoDetect := autoProxyConfig()
	return sharedPACResolver(pacURL, autoDetect)
}

func sharedPACResolver(pacURL string, autoDetect bool) func(*url.URL) (*url.URL, bool) {
	pacShared.mu.Lock()
	defer pacShared.mu.Unlock()
	if pacShared.resolver != nil && pacShared.pacURL == pacURL && pacShared.autoDetect == autoDetect {
		return pacShared.resolver.proxyFor
	}
	if pacShared.resolver != nil {
		pacShared.resolver.close()
		pacShared.resolver = nil
	}
	r := newPACResolver(pacURL, autoDetect)
	if r == nil {
		return nil
	}
	pacShared.pacURL, pacShared.autoDetect, pacShared.resolver = pacURL, autoDetect, r
	return r.proxyFor
}
