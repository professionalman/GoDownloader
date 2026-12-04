package networkpolicy

import (
	"math"
	"strings"
	"testing"
)

func TestValidateProxyCov(t *testing.T) {
	long := strings.Repeat("a", 256)
	tooManyNoProxy := make([]string, 129)
	for i := range tooManyNoProxy {
		tooManyNoProxy[i] = "h"
	}
	cases := []struct {
		name    string
		p       *ProxyPolicy
		wantErr string
	}{
		{"nil", nil, ""},
		{"disabled empty", &ProxyPolicy{Mode: ProxyModeDisabled}, ""},
		{"system empty", &ProxyPolicy{Mode: ProxyModeSystem, NoProxy: []string{"localhost"}}, ""},
		{"system with host", &ProxyPolicy{Mode: ProxyModeSystem, Host: "h"}, "only valid for custom"},
		{"disabled with port", &ProxyPolicy{Mode: ProxyModeDisabled, Port: 1}, "only valid for custom"},
		{"disabled with user", &ProxyPolicy{Mode: ProxyModeDisabled, Username: "u"}, "only valid for custom"},
		{"custom ok http", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "proxy.local", Port: 8080}, ""},
		{"custom ok https", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTPS, Host: "proxy.local", Port: 1}, ""},
		{"custom ok socks", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolSOCKS5, Host: "10.0.0.1", Port: 65535, Username: "user"}, ""},
		{"custom bad protocol", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: "ftp", Host: "h", Port: 1}, "unsupported proxy protocol"},
		{"custom blank host", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "  ", Port: 1}, "host is required"},
		{"custom port zero", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "h", Port: 0}, "port must be"},
		{"custom port big", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "h", Port: 65536}, "port must be"},
		{"custom host long", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: long, Port: 1}, "too long"},
		{"custom user long", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "h", Port: 1, Username: long + "b"}, "too long"},
		{"custom host control", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "h\x01", Port: 1}, "control characters"},
		{"custom user control", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "h", Port: 1, Username: "u\t"}, "control characters"},
		{"custom host creds", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "u:p@h", Port: 1}, "must not include credentials"},
		{"custom host path", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "h/path", Port: 1}, "must not include credentials"},
		{"custom host query", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "h?q=1", Port: 1}, "must not include credentials"},
		{"custom host fragment", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "h#f", Port: 1}, "must not include credentials"},
		{"custom host unparsable", &ProxyPolicy{Mode: ProxyModeCustom, Protocol: ProxyProtocolHTTP, Host: "[::1", Port: 1}, "must not include credentials"},
		{"invalid mode", &ProxyPolicy{Mode: "weird"}, "invalid proxy mode"},
		{"too many noProxy", &ProxyPolicy{Mode: ProxyModeSystem, NoProxy: tooManyNoProxy}, "cannot exceed 128"},
		{"noProxy entry long", &ProxyPolicy{Mode: ProxyModeSystem, NoProxy: []string{long}}, "invalid noProxy entry"},
		{"noProxy entry control", &ProxyPolicy{Mode: ProxyModeSystem, NoProxy: []string{"a\nb"}}, "invalid noProxy entry"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateProxy(tc.p)
			assertErr(t, err, tc.wantErr)
		})
	}
}

func assertErr(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want containing %q", err, want)
	}
}

func TestValidateHeadersCov(t *testing.T) {
	many := make([]HTTPHeader, 33)
	for i := range many {
		many[i] = HTTPHeader{Name: "X-H"}
	}
	cases := []struct {
		name    string
		headers []HTTPHeader
		wantErr string
	}{
		{"too many", many, "cannot exceed 32"},
		{"empty name", []HTTPHeader{{Name: "  "}}, "invalid HTTP header name"},
		{"long name", []HTTPHeader{{Name: strings.Repeat("x", 129)}}, "invalid HTTP header name"},
		{"bad token", []HTTPHeader{{Name: "X Bad"}}, "invalid HTTP header name"},
		{"forbidden host", []HTTPHeader{{Name: "Host", Value: "x"}}, "transport-owned"},
		{"value CRLF", []HTTPHeader{{Name: "X-A", Value: "a\r\nb"}}, "invalid value"},
		{"value NUL", []HTTPHeader{{Name: "X-A", Value: "a\x00"}}, "invalid value"},
		{"value long", []HTTPHeader{{Name: "X-A", Value: strings.Repeat("v", 8193)}}, "invalid value"},
		{"ok", []HTTPHeader{{Name: " X-A ", Value: "v"}, {Name: "Cookie"}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertErr(t, ValidateHeaders(tc.headers), tc.wantErr)
		})
	}

	headers := []HTTPHeader{{Name: " X-A ", Value: "v"}, {Name: "Cookie"}}
	if err := ValidateHeaders(headers); err != nil {
		t.Fatal(err)
	}
	if headers[0].Name != "X-A" || !headers[0].HasValue || headers[0].Sensitive {
		t.Fatalf("header 0 = %+v", headers[0])
	}
	if !headers[1].Sensitive || headers[1].HasValue {
		t.Fatalf("header 1 = %+v", headers[1])
	}
}

func TestValidateDirectCov(t *testing.T) {
	assertErr(t, ValidateDirect(nil), "")
	assertErr(t, ValidateDirect(&DirectConnectionPolicy{Split: 0, MaxConnectionsPerServer: 1, MinSplitSizeBytes: 1 << 20}), "between 1 and 16")
	assertErr(t, ValidateDirect(&DirectConnectionPolicy{Split: 1, MaxConnectionsPerServer: 17, MinSplitSizeBytes: 1 << 20}), "between 1 and 16")
	assertErr(t, ValidateDirect(&DirectConnectionPolicy{Split: 1, MaxConnectionsPerServer: 1, MinSplitSizeBytes: 1<<20 - 1}), "minimum split size")
	assertErr(t, ValidateDirect(&DirectConnectionPolicy{Split: 1, MaxConnectionsPerServer: 1, MinSplitSizeBytes: 1<<30 + 1}), "minimum split size")
}

func TestValidateNetworkPolicyCov(t *testing.T) {
	valid := func() *JobNetworkPolicy {
		return &JobNetworkPolicy{
			Proxy:             ProxyPolicy{Mode: ProxyModeSystem},
			UserAgent:         "agent/1",
			HTTPHeaders:       []HTTPHeader{{Name: "X-A", Value: "b"}},
			DirectConnections: &DirectConnectionPolicy{Split: 4, MaxConnectionsPerServer: 4, MinSplitSizeBytes: 1 << 20},
		}
	}
	cases := []struct {
		name    string
		mutate  func(p *JobNetworkPolicy)
		wantErr string
	}{
		{"valid", func(*JobNetworkPolicy) {}, ""},
		{"no direct", func(p *JobNetworkPolicy) { p.DirectConnections = nil }, ""},
		{"download negative", func(p *JobNetworkPolicy) { p.DownloadLimitBytesPerSecond = -1 }, "bandwidth"},
		{"upload negative", func(p *JobNetworkPolicy) { p.UploadLimitBytesPerSecond = -1 }, "bandwidth"},
		{"proxy invalid", func(p *JobNetworkPolicy) { p.Proxy.Mode = "x" }, "invalid proxy mode"},
		{"ua long", func(p *JobNetworkPolicy) { p.UserAgent = strings.Repeat("a", 1025) }, "invalid User-Agent"},
		{"ua control", func(p *JobNetworkPolicy) { p.UserAgent = "a\nb" }, "invalid User-Agent"},
		{"headers invalid", func(p *JobNetworkPolicy) { p.HTTPHeaders = []HTTPHeader{{Name: "Host"}} }, "transport-owned"},
		{"retry invalid", func(p *JobNetworkPolicy) { p.RetryPolicy.MaxAttempts = -1 }, "retry policy"},
		{"timeout invalid", func(p *JobNetworkPolicy) { p.TimeoutPolicy.ConnectTimeoutSeconds = -1 }, "timeout"},
		{"direct invalid", func(p *JobNetworkPolicy) { p.DirectConnections.Split = 0 }, "between 1 and 16"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := valid()
			tc.mutate(p)
			assertErr(t, ValidateNetworkPolicy(p), tc.wantErr)
		})
	}
	assertErr(t, ValidateNetworkPolicy(nil), "")
}

func TestValidateSeedingCov(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	i := func(v int64) *int64 { return &v }
	cases := []struct {
		name    string
		p       SeedingPolicy
		wantErr string
	}{
		{"none", SeedingPolicy{Mode: SeedingModeNone}, ""},
		{"unlimited", SeedingPolicy{Mode: SeedingModeUnlimited}, ""},
		{"none with ratio", SeedingPolicy{Mode: SeedingModeNone, RatioLimit: f(1)}, "does not accept thresholds"},
		{"unlimited with time", SeedingPolicy{Mode: SeedingModeUnlimited, TimeLimitSeconds: i(1)}, "does not accept thresholds"},
		{"ratio ok", SeedingPolicy{Mode: SeedingModeRatio, RatioLimit: f(1000)}, ""},
		{"ratio missing", SeedingPolicy{Mode: SeedingModeRatio}, "one valid ratio"},
		{"ratio NaN", SeedingPolicy{Mode: SeedingModeRatio, RatioLimit: f(math.NaN())}, "one valid ratio"},
		{"ratio Inf", SeedingPolicy{Mode: SeedingModeRatio, RatioLimit: f(math.Inf(1))}, "one valid ratio"},
		{"ratio zero", SeedingPolicy{Mode: SeedingModeRatio, RatioLimit: f(0)}, "one valid ratio"},
		{"ratio too big", SeedingPolicy{Mode: SeedingModeRatio, RatioLimit: f(1000.5)}, "one valid ratio"},
		{"ratio with time", SeedingPolicy{Mode: SeedingModeRatio, RatioLimit: f(1), TimeLimitSeconds: i(1)}, "one valid ratio"},
		{"duration ok", SeedingPolicy{Mode: SeedingModeDuration, TimeLimitSeconds: i(315360000)}, ""},
		{"duration too long", SeedingPolicy{Mode: SeedingModeDuration, TimeLimitSeconds: i(315360001)}, "one valid duration"},
		{"duration zero", SeedingPolicy{Mode: SeedingModeDuration, TimeLimitSeconds: i(0)}, "one valid duration"},
		{"duration with ratio", SeedingPolicy{Mode: SeedingModeDuration, TimeLimitSeconds: i(1), RatioLimit: f(1)}, "one valid duration"},
		{"both ok", SeedingPolicy{Mode: SeedingModeRatioOrDuration, TimeLimitSeconds: i(1), RatioLimit: f(1)}, ""},
		{"both missing time", SeedingPolicy{Mode: SeedingModeRatioOrDuration, RatioLimit: f(1)}, "ratio_or_duration"},
		{"both missing ratio", SeedingPolicy{Mode: SeedingModeRatioOrDuration, TimeLimitSeconds: i(1)}, "ratio_or_duration"},
		{"invalid", SeedingPolicy{Mode: "x"}, "invalid seeding mode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertErr(t, ValidateSeeding(tc.p), tc.wantErr)
		})
	}
}

func TestValidateTrackerURLsCov(t *testing.T) {
	got, err := ValidateTrackerURLs([]string{" udp://t.example:80/announce ", "udp://t.example:80/announce", "WSS://x.example/a", "http://a.example"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"udp://t.example:80/announce", "WSS://x.example/a", "http://a.example"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v want %v", got, want)
	}
	cases := []struct {
		name    string
		in      []string
		max     int
		wantErr string
	}{
		{"too many", []string{"http://a", "http://b"}, 1, "too many"},
		{"empty", []string{" "}, 5, "invalid tracker URL"},
		{"long", []string{"http://a/" + strings.Repeat("x", 2048)}, 5, "invalid tracker URL"},
		{"control", []string{"http://a/\x01"}, 5, "invalid tracker URL"},
		{"no host", []string{"http:///path"}, 5, "invalid tracker URL"},
		{"userinfo", []string{"http://u:p@a/"}, 5, "invalid tracker URL"},
		{"parse error", []string{"http://[::1"}, 5, "invalid tracker URL"},
		{"bad scheme", []string{"ftp://a/"}, 5, "unsupported tracker URL scheme"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ValidateTrackerURLs(tc.in, tc.max)
			if res != nil {
				t.Fatalf("expected nil result, got %v", res)
			}
			assertErr(t, err, tc.wantErr)
		})
	}
}

func TestValidateTrackerSourceCov(t *testing.T) {
	ok := TrackerSourceInput{Name: "List", URL: "https://example.com/list.txt", RefreshIntervalSeconds: 900}
	cases := []struct {
		name    string
		mutate  func(*TrackerSourceInput)
		wantErr string
	}{
		{"ok", func(*TrackerSourceInput) {}, ""},
		{"ok max", func(in *TrackerSourceInput) { in.RefreshIntervalSeconds = 2592000; in.URL = "http://x.example" }, ""},
		{"blank name", func(in *TrackerSourceInput) { in.Name = " " }, "invalid tracker source name"},
		{"long name", func(in *TrackerSourceInput) { in.Name = strings.Repeat("n", 101) }, "invalid tracker source name"},
		{"control name", func(in *TrackerSourceInput) { in.Name = "a\x7f" }, "invalid tracker source name"},
		{"interval low", func(in *TrackerSourceInput) { in.RefreshIntervalSeconds = 899 }, "refresh interval"},
		{"interval high", func(in *TrackerSourceInput) { in.RefreshIntervalSeconds = 2592001 }, "refresh interval"},
		{"ftp", func(in *TrackerSourceInput) { in.URL = "ftp://example.com/a" }, "HTTP(S) URL"},
		{"creds", func(in *TrackerSourceInput) { in.URL = "https://u:p@example.com/a" }, "HTTP(S) URL"},
		{"no host", func(in *TrackerSourceInput) { in.URL = "https:///a" }, "HTTP(S) URL"},
		{"parse error", func(in *TrackerSourceInput) { in.URL = "https://[::1" }, "HTTP(S) URL"},
		{"control url", func(in *TrackerSourceInput) { in.URL = "https://example.com/a\tb" }, "HTTP(S) URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := ok
			tc.mutate(&in)
			assertErr(t, ValidateTrackerSource(in), tc.wantErr)
		})
	}
}

func TestHeaderClassifiersCov(t *testing.T) {
	for _, tc := range []struct {
		name               string
		sensitive, forbids bool
	}{
		{" Authorization ", true, false},
		{"COOKIE", true, false},
		{"x-api-key", true, false},
		{"Host", false, true},
		{" transfer-encoding", false, true},
		{"X-Custom", false, false},
	} {
		if got := IsSensitiveHeader(tc.name); got != tc.sensitive {
			t.Errorf("IsSensitiveHeader(%q)=%v", tc.name, got)
		}
		if got := IsTerminalHTTPHeader(tc.name); got != tc.forbids {
			t.Errorf("IsTerminalHTTPHeader(%q)=%v", tc.name, got)
		}
	}
}

func TestEffectiveLimitCov(t *testing.T) {
	for _, tc := range []struct{ global, perJob, want int64 }{
		{0, 0, 0},
		{0, 500, 500},
		{-1, 7, 7},
		{100, 0, 100},
		{100, -5, 100},
		{100, 200, 100},
		{300, 200, 200},
		{200, 200, 200},
	} {
		if got := EffectiveLimit(tc.global, tc.perJob); got != tc.want {
			t.Errorf("EffectiveLimit(%d,%d)=%d want %d", tc.global, tc.perJob, got, tc.want)
		}
	}
}

func TestProjectAndIntersectCapabilitiesCov(t *testing.T) {
	c := EngineCapabilities{
		Pause: true, Resume: true, Proxy: true,
		ProxyProtocols: []ProxyProtocol{ProxyProtocolHTTP, ProxyProtocolSOCKS5},
		StartupOnly:    map[string]bool{"proxy": true},
	}
	immutable := ProjectCapabilities(c, false)
	if !immutable.Pause.Supported || immutable.Pause.MutableNow || immutable.Pause.Reason != "not mutable in the current job state" {
		t.Fatalf("pause immutable = %+v", immutable.Pause)
	}
	if immutable.Cancel.Supported || immutable.Cancel.Reason != "unsupported by the selected download strategy" {
		t.Fatalf("cancel = %+v", immutable.Cancel)
	}
	mutable := ProjectCapabilities(c, true)
	if !mutable.Pause.MutableNow || mutable.Pause.Reason != "" {
		t.Fatalf("pause mutable = %+v", mutable.Pause)
	}
	if !mutable.Proxy.StartupOnly || mutable.Proxy.MutableNow || mutable.Proxy.Reason != "applied when a new engine process starts" {
		t.Fatalf("proxy = %+v", mutable.Proxy)
	}
	if strings.Join(mutable.Proxy.SupportedProtocols, ",") != "http,socks5" {
		t.Fatalf("protocols = %v", mutable.Proxy.SupportedProtocols)
	}

	if got := IntersectCapabilities(nil); got.Pause.Supported || got.Proxy.SupportedProtocols != nil {
		t.Fatalf("empty intersect = %+v", got)
	}
	other := ProjectCapabilities(EngineCapabilities{Pause: true, Proxy: true, ProxyProtocols: []ProxyProtocol{ProxyProtocolSOCKS5, ProxyProtocolHTTPS}}, true)
	merged := IntersectCapabilities([]JobCapabilities{mutable, other})
	if !merged.Pause.Supported || !merged.Pause.MutableNow {
		t.Fatalf("pause merged = %+v", merged.Pause)
	}
	if merged.Resume.Supported || merged.Resume.Reason != "not supported by every selected source" {
		t.Fatalf("resume merged = %+v", merged.Resume)
	}
	if !merged.Proxy.StartupOnly || merged.Proxy.MutableNow || strings.Join(merged.Proxy.SupportedProtocols, ",") != "socks5" {
		t.Fatalf("proxy merged = %+v", merged.Proxy)
	}
}
