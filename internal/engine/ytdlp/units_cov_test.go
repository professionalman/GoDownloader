package ytdlp

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"downloader/internal/applog"
	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// ---- progress parsing -------------------------------------------------------------------------------------------

func TestParseProgressLine_StructuredAndLegacyVariants(t *testing.T) {
	cases := []struct {
		name string
		line string
		want *progressInfo
	}{
		{"unparsable percent is zero", "__GODOWNLOADER_PROGRESS__:N/A%|NA|NA|NA|NA|NA", &progressInfo{}},
		{"percent above 100 is clamped", "__GODOWNLOADER_PROGRESS__:150.0%|10|100|100|5|1",
			&progressInfo{Percent: 100, TotalBytes: 100, DownloadedBytes: 10, Speed: 5, ETASeconds: 1}},
		{"estimated total fills missing total and downloaded", "__GODOWNLOADER_PROGRESS__: 50.0%|NA|NA|1000|200|4",
			&progressInfo{Percent: 50, TotalBytes: 1000, DownloadedBytes: 500, Speed: 200, ETASeconds: 4}},
		{"five-field template derives downloaded bytes", "__GODOWNLOADER_PROGRESS__:40%|NA|1000|200|5",
			&progressInfo{Percent: 40, TotalBytes: 1000, DownloadedBytes: 400, Speed: 200, ETASeconds: 5}},
		{"five-field template clamps negatives", "__GODOWNLOADER_PROGRESS__:10%|-5|-1|-3|-4",
			&progressInfo{Percent: 10}},
		{"prefixed by yt-dlp output", "[download] __GODOWNLOADER_PROGRESS__:20%|20|100|100|1|2",
			&progressInfo{Percent: 20, TotalBytes: 100, DownloadedBytes: 20, Speed: 1, ETASeconds: 2}},
		{"legacy download: template", "download:  42.5%|100|1000|50|3",
			&progressInfo{Percent: 42.5, TotalBytes: 1000, DownloadedBytes: 100, Speed: 50, ETASeconds: 3}},
		{"legacy negative percent is zero", "download:-5%|0|1000|0|0", &progressInfo{TotalBytes: 1000}},
		{"legacy clamps", "download:150%|-1|-2|-3|-4", &progressInfo{Percent: 100}},
		{"legacy derives downloaded bytes", "download:50%|0|1000|0|0",
			&progressInfo{Percent: 50, TotalBytes: 1000, DownloadedBytes: 500}},
		{"legacy with too few fields is not progress", "download:1|2|3", nil},
		{"structured with too few fields is not progress", "__GODOWNLOADER_PROGRESS__:1|2|3", nil},
		{"completion line", "[download] 100% of 10.00MiB in 00:00:01 at 5.00MiB/s",
			&progressInfo{Percent: 100, TotalBytes: 10 << 20, DownloadedBytes: 10 << 20}},
		{"human line with GiB, KiB/s and h:m:s ETA", "[download]  42.0% of ~1.50GiB at  2.00KiB/s ETA 1:02:03",
			&progressInfo{Percent: 42, TotalBytes: 1610612736, DownloadedBytes: 676457349, Speed: 2048, ETASeconds: 3723}},
		{"human line with bytes and unknown speed/eta", "[download]  10.0% of 512B at Unknown ETA Unknown",
			&progressInfo{Percent: 10, TotalBytes: 512, DownloadedBytes: 51}},
		{"human line with unparsable size", "[download]  10.0% of junkMiB at 1.00MiB/s ETA 00:05",
			&progressInfo{Percent: 10, Speed: 1 << 20, ETASeconds: 5}},
		{"unrelated output", "[youtube] abc: Downloading webpage", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseProgressLine(tc.line)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseProgressLine(%q) = %+v, want %+v", tc.line, got, tc.want)
			}
		})
	}
}

func TestProgressNumberParsers(t *testing.T) {
	for in, want := range map[string]int64{"": 0, "NA": 0, "Unknown": 0, "~": 0, " 42 ": 42, "12.9": 12, "abc": 0, "-7": -7} {
		if got := parseNumberOrNA(in); got != want {
			t.Errorf("parseNumberOrNA(%q) = %d, want %d", in, got, want)
		}
	}
	for in, want := range map[string]int64{"": 0, "~": 0, "Unknown": 0, "Unknown B": 0, "2KiB": 2048, "1.5MiB": 1572864,
		"1GiB": 1 << 30, "512B": 512, "100": 100, "xyzMiB": 0} {
		if got := parseSizeString(in); got != want {
			t.Errorf("parseSizeString(%q) = %d, want %d", in, got, want)
		}
	}
	for in, want := range map[string]int64{"": 0, "Unknown B/s": 0, "2.00KiB/s": 2048, "3B/s": 3} {
		if got := parseSpeedString(in); got != want {
			t.Errorf("parseSpeedString(%q) = %d, want %d", in, got, want)
		}
	}
	for in, want := range map[string]int64{"": 0, "Unknown": 0, "05": 5, "1:30": 90, "1:02:03": 3723, "aa:10": 0, "1:xx": 0} {
		if got := parseETAString(in); got != want {
			t.Errorf("parseETAString(%q) = %d, want %d", in, got, want)
		}
	}
}

// ---- analyzer helpers -------------------------------------------------------------------------------------------

func TestNormalizeFormats_SkipsStoryboardsAndLabelsQuality(t *testing.T) {
	raw := []ytdlpFormat{
		{FormatID: "sb0", Extension: "mhtml"}, // storyboard without codec info
		{FormatID: "none", Extension: "mp4", VCodec: "none", ACodec: "none"},
		{FormatID: "dash", Extension: "mp4", VCodec: "avc1", ACodec: "none", FormatNote: "DASH video", FileSizeAp: 700},
		{FormatID: "bare", Extension: "mp4", VCodec: "avc1"},
		{FormatID: "hfr", Extension: "webm", Width: 1920, Height: 1080, FPS: 60, VCodec: "vp9", ACodec: "none", FileSize: 9},
		{FormatID: "aud", Extension: "m4a", VCodec: "none", ACodec: "mp4a.40.2", ABR: 128},
	}
	got := normalizeFormats(raw)
	byID := map[string]job.MediaFormat{}
	for _, f := range got {
		byID[f.FormatID] = f
	}
	if len(got) != 4 || byID["sb0"].FormatID != "" || byID["none"].FormatID != "" {
		t.Fatalf("storyboards and codec-less formats must be skipped, got %+v", got)
	}
	if got[0].FormatID != "hfr" || got[len(got)-1].FormatID != "aud" {
		t.Fatalf("expected highest video first and audio-only last, got order %v", []string{got[0].FormatID, got[1].FormatID, got[2].FormatID, got[3].FormatID})
	}
	checks := map[string]job.MediaFormat{
		"hfr":  {FormatID: "hfr", Extension: "webm", Resolution: "1920x1080", FileSize: 9, VCodec: "vp9", FPS: 60, Quality: "1080p60"},
		"dash": {FormatID: "dash", Extension: "mp4", FileSize: 700, VCodec: "avc1", Quality: "DASH video", Note: "DASH video"},
		"bare": {FormatID: "bare", Extension: "mp4", VCodec: "avc1", Quality: "unknown"},
		"aud":  {FormatID: "aud", Extension: "m4a", ACodec: "mp4a.40.2", Quality: "audio only", ABR: 128},
	}
	for id, want := range checks {
		if !reflect.DeepEqual(byID[id], want) {
			t.Errorf("format %s = %+v, want %+v", id, byID[id], want)
		}
	}
}

func TestCleanErrorLine_Variants(t *testing.T) {
	cases := map[string]string{
		"WARNING: x\nERROR: [generic] Unsupported URL: https://e.x\n": "[generic] Unsupported URL: https://e.x",
		"WARNING: x\nERROR something odd without a colon":             "ERROR something odd without a colon",
		"first line\nlast line\n":                                     "last line",
		"ERROR: first\nERROR: second":                                 "second",
	}
	for in, want := range cases {
		if got := cleanErrorLine(in); got != want {
			t.Errorf("cleanErrorLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSelectBestAudioFormat_TieBreakers(t *testing.T) {
	audio := func(id, codec string, abr, tbr float64, size int64) ytdlpFormat {
		return ytdlpFormat{FormatID: id, Extension: "webm", VCodec: "none", ACodec: codec, ABR: abr, TBR: tbr, FileSize: size}
	}
	cases := []struct {
		name string
		raw  []ytdlpFormat
		want string // "" means no audio-only format
	}{
		{"higher total bitrate wins on equal abr", []ytdlpFormat{audio("a", "opus", 128, 130, 1), audio("b", "opus", 128, 140, 1)}, "b"},
		{"opus beats aac beats others", []ytdlpFormat{audio("v", "vorbis", 128, 128, 1), audio("m", "mp4a.40.2", 128, 128, 1), audio("o", "OPUS", 128, 128, 1)}, "o"},
		{"aac beats unknown codec", []ytdlpFormat{audio("v", "vorbis", 96, 96, 1), audio("m", "AAC", 96, 96, 1)}, "m"},
		{"larger file wins when codec ties", []ytdlpFormat{audio("small", "opus", 64, 64, 100), audio("large", "opus", 64, 64, 200)}, "large"},
		{"format id breaks a full tie", []ytdlpFormat{audio("251", "opus", 64, 64, 5), audio("250", "opus", 64, 64, 5)}, "250"},
		{"video formats are never chosen", []ytdlpFormat{{FormatID: "18", VCodec: "avc1", ACodec: "mp4a"}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			best := selectBestAudioFormat(tc.raw, normalizeFormats(tc.raw))
			if tc.want == "" {
				if best != nil {
					t.Fatalf("expected no best audio, got %+v", best)
				}
				return
			}
			if best == nil || best.FormatID != tc.want {
				t.Fatalf("best audio = %+v, want %s", best, tc.want)
			}
		})
	}
}

func TestAudioCodecPriority(t *testing.T) {
	for codec, want := range map[string]int{"opus": 1, "OPUS": 1, "mp4a.40.2": 2, "aac": 2, "AAC-LC": 2, "vorbis": 3, "": 3} {
		if got := audioCodecPriority(codec); got != want {
			t.Errorf("audioCodecPriority(%q) = %d, want %d", codec, got, want)
		}
	}
}

func TestNormalizeSubtitles_MergesNativeAutoIntoManualAndSkipsBlankKeys(t *testing.T) {
	rawSubs := map[string][]ytdlpSubtitleEntry{"fr": {{Ext: "vtt"}}}
	rawAuto := map[string][]ytdlpSubtitleEntry{
		"fr":  {{Ext: "srv3", Name: "French (auto-generated)"}, {Ext: " vtt "}},
		"   ": {{Ext: "vtt", Name: "blank key"}},
	}
	got := normalizeSubtitles(rawSubs, rawAuto, "")
	want := &job.SubtitleCapabilities{Tracks: []job.SubtitleTrack{{
		Language: "fr", Name: "French (auto-generated)", Manual: true, Auto: true, Formats: []string{"srv3", "vtt"},
	}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizeSubtitles = %+v, want %+v", got, want)
	}
}

func TestIsEnglishTranslationEntry_Heuristics(t *testing.T) {
	subs := func(keys ...string) map[string][]ytdlpSubtitleEntry {
		m := map[string][]ytdlpSubtitleEntry{}
		for _, k := range keys {
			m[k] = []ytdlpSubtitleEntry{{Ext: "vtt"}}
		}
		return m
	}
	plain := ytdlpSubtitleEntry{Ext: "vtt"}
	cases := []struct {
		name    string
		entry   ytdlpSubtitleEntry
		lang    string
		manual  map[string][]ytdlpSubtitleEntry
		auto    map[string][]ytdlpSubtitleEntry
		spoken  string
		want    bool
		comment string
	}{
		{name: "non-English key", entry: plain, lang: "fr", want: false},
		{name: "translated name", entry: ytdlpSubtitleEntry{Name: "English (Translated)"}, lang: "en", want: true},
		{name: "from-language name", entry: ytdlpSubtitleEntry{Name: "English from German"}, lang: "en-US", want: true},
		{name: "tlang=en URL", entry: ytdlpSubtitleEntry{URL: "https://www.youtube.com/api/timedtext?lang=de&tlang=en"}, lang: "en", want: true},
		{name: "native lang=en URL", entry: ytdlpSubtitleEntry{URL: "https://www.youtube.com/api/timedtext?lang=en"}, lang: "en", want: false},
		{name: "unparsable URL falls through", entry: ytdlpSubtitleEntry{URL: "://bad"}, lang: "en", want: false},
		{name: "English original track exists", entry: plain, lang: "en", auto: subs("en-orig", "en"), want: false},
		{name: "non-English original track exists", entry: plain, lang: "en", auto: subs("de-orig", "en"), want: true},
		{name: "orig key itself is not a translation", entry: plain, lang: "en-orig", auto: subs("de-orig"), want: false},
		{name: "English spoken language", entry: plain, lang: "en", spoken: "en-us", want: false},
		{name: "non-English spoken language", entry: plain, lang: "en", spoken: "de", want: true},
		{name: "only non-English manual tracks", entry: plain, lang: "en", manual: subs("de", "fr-FR"), want: true},
		{name: "English manual track present", entry: plain, lang: "en", manual: subs("de", "en_GB"), want: false},
		{name: "no signal at all", entry: plain, lang: "en_GB", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isEnglishTranslationEntry(tc.entry, tc.lang, tc.manual, tc.auto, tc.spoken); got != tc.want {
				t.Fatalf("isEnglishTranslationEntry(%q) = %v, want %v", tc.lang, got, tc.want)
			}
		})
	}
}

func TestIsNativeAutoCaption_Heuristics(t *testing.T) {
	keys := func(ks ...string) map[string][]ytdlpSubtitleEntry {
		m := map[string][]ytdlpSubtitleEntry{}
		for _, k := range ks {
			m[k] = []ytdlpSubtitleEntry{{Ext: "vtt"}}
		}
		return m
	}
	plain := []ytdlpSubtitleEntry{{Ext: "vtt"}}
	cases := []struct {
		name    string
		lang    string
		entries []ytdlpSubtitleEntry
		manual  map[string][]ytdlpSubtitleEntry
		auto    map[string][]ytdlpSubtitleEntry
		spoken  string
		want    bool
	}{
		{name: "blank key", lang: "  ", entries: plain, want: false},
		{name: "explicit orig key", lang: "pa-orig", entries: plain, want: true},
		{name: "tlang URL is a translation", lang: "de", entries: []ytdlpSubtitleEntry{{URL: "https://x/timedtext?lang=en&tlang=de"}}, want: false},
		{name: "translated name", lang: "de", entries: []ytdlpSubtitleEntry{{Name: "German (translated)"}}, want: false},
		{name: "original name", lang: "ja", entries: []ytdlpSubtitleEntry{{Name: "Japanese (Original)"}}, auto: keys("pa-orig"), want: true},
		{name: "regional variant of the orig language", lang: "pa-IN", entries: plain, auto: keys("pa-orig", "pa-IN", "en"), want: true},
		{name: "other language next to an orig track", lang: "en", entries: plain, auto: keys("pa-orig", "en"), want: false},
		{name: "regional spoken language matches base", lang: "pt-PT", entries: plain, spoken: "pt-br", want: true},
		{name: "spoken language mismatch", lang: "es", entries: plain, spoken: "pt-br", want: false},
		{name: "manual regional variant matches", lang: "es-MX", entries: plain, manual: keys("es-419"), want: true},
		{name: "no evidence defaults to native", lang: "de", entries: plain, manual: keys("es-419"), want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isNativeAutoCaption(tc.lang, tc.entries, tc.manual, tc.auto, tc.spoken); got != tc.want {
				t.Fatalf("isNativeAutoCaption(%q) = %v, want %v", tc.lang, got, tc.want)
			}
		})
	}
}

// What yt-dlp gets must lead back to exactly the host, user name and password of the settings, and the log must hide it.
func TestProxySignInIsEscaped(t *testing.T) {
	redactor := applog.NewRedactor("")
	for _, host := range []string{"proxy.local", "[2001:db8::7]", "2001:db8::1"} {
		for _, secret := range []string{"p@ss:w/o?r#d %41+\\\"'<>&=", "geheim ü€"} {
			raw := proxyURL(networkpolicy.ProxyPolicy{Protocol: networkpolicy.ProxyProtocolSOCKS5, Host: host, Port: 1080, Username: `DOM\` + secret}, secret)
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("%s: %v", raw, err)
			}
			password, _ := u.User.Password()
			if u.Hostname() != strings.Trim(host, "[]") || u.Port() != "1080" || u.User.Username() != `DOM\`+secret || password != secret {
				t.Errorf("%s leads to host %s, port %s, user %s, password %s", raw, u.Hostname(), u.Port(), u.User.Username(), password)
			}
			if strings.Contains(raw, "+") {
				t.Errorf("%s: yt-dlp reads the plus sign as a space", raw)
			}
			if got, want := redactor.Redact("proxy "+raw+" failed"), "proxy socks5://<redacted>@"+u.Host+" failed"; got != want {
				t.Errorf("log %q, want %q", got, want)
			}
		}
	}
}

// ---- network arguments ------------------------------------------------------------------------------------------

func TestAppendNetworkArgs_ProxyAndHeaderVariants(t *testing.T) {
	cases := []struct {
		name    string
		runtime *networkpolicy.RuntimePolicy
		want    []string
	}{
		{"nil policy leaves args untouched", nil, []string{"--base"}},
		{"disabled proxy clears the proxy", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeDisabled},
		}}, []string{"--base", "--proxy", ""}},
		{"system proxy adds nothing", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeSystem},
		}}, []string{"--base"}},
		{"custom proxy with user and password", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolSOCKS5, Host: "h", Port: 1080, Username: "u"},
		}, ProxyPassword: "p"}, []string{"--base", "--proxy", "socks5://u:p@h:1080"}},
		{"custom proxy with user only", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolHTTP, Host: "h", Port: 8080, Username: "u"},
		}}, []string{"--base", "--proxy", "http://u@h:8080"}},
		{"password without user is not sent", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			Proxy: networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolHTTPS, Host: "h", Port: 443},
		}, ProxyPassword: "p"}, []string{"--base", "--proxy", "https://h:443"}},
		{"headers without a resolvable value are dropped", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			HTTPHeaders: []networkpolicy.HTTPHeader{{Name: "X-Empty"}, {Name: "Authorization", Sensitive: true, Value: "persisted"}, {Name: "X-A", Value: "1"}},
		}}, []string{"--base", "--add-header", "X-A:1"}},
		{"zero limits and retries add nothing", &networkpolicy.RuntimePolicy{Policy: networkpolicy.JobNetworkPolicy{
			RetryPolicy: networkpolicy.RetryPolicy{MaxAttempts: 1}, TimeoutPolicy: networkpolicy.TimeoutPolicy{ConnectTimeoutSeconds: 9},
		}}, []string{"--base", "--retries", "0", "--fragment-retries", "0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := appendNetworkArgs([]string{"--base"}, tc.runtime); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("appendNetworkArgs = %q, want %q", got, tc.want)
			}
		})
	}
}

// ---- engine surface ---------------------------------------------------------------------------------------------

func TestEngine_GateAccessorsWithoutGate(t *testing.T) {
	e := &Engine{} // no usage gate configured
	if e.UsageGate() != nil || e.InUse() || e.MaintenancePending() {
		t.Fatal("an engine without a gate is never in use or under maintenance")
	}
	release, err := e.AcquireUse()
	if err != nil || release == nil {
		t.Fatalf("AcquireUse: release nil=%v, err=%v; want a no-op release", release == nil, err)
	}
	release()
	exclusive, err := e.TryExclusive()
	if err != nil || exclusive == nil {
		t.Fatalf("TryExclusive: release nil=%v, err=%v; want a no-op release", exclusive == nil, err)
	}
	exclusive()
	if e.InUse() {
		t.Fatal("no-op releases must not leave the engine in use")
	}
}

func TestEngine_UsageGateAccessorSharesState(t *testing.T) {
	e := NewEngine("yt-dlp", "")
	gate := e.UsageGate()
	if gate == nil || gate != e.UsageGate() {
		t.Fatal("UsageGate must return the engine's single gate")
	}
	release, err := gate.AcquireUse()
	if err != nil {
		t.Fatal(err)
	}
	if !e.InUse() {
		t.Fatal("a use acquired on the returned gate must show on the engine")
	}
	if _, err := e.TryExclusive(); !errors.Is(err, ErrToolInUse) {
		t.Fatalf("maintenance must be refused while in use, got %v", err)
	}
	release()
	if e.InUse() {
		t.Fatal("engine still in use after release")
	}
}

func TestEngine_CapabilitiesAreStartupOnlyMediaControls(t *testing.T) {
	caps := NewEngine("yt-dlp", "").Capabilities()
	if caps.Pause || caps.Resume || caps.Connections || caps.FileSelection || caps.Trackers || caps.SeedingPolicy || caps.PerJobUploadLimit {
		t.Fatalf("yt-dlp cannot pause, resume or select files: %+v", caps)
	}
	if !caps.Cancel || !caps.Retry || !caps.GlobalDownloadLimit || !caps.PerJobDownloadLimit || !caps.Proxy ||
		!caps.UserAgent || !caps.CustomHeaders || !caps.RetryPolicy || !caps.TimeoutPolicy {
		t.Fatalf("missing media controls: %+v", caps)
	}
	wantProtocols := []networkpolicy.ProxyProtocol{networkpolicy.ProxyProtocolHTTP, networkpolicy.ProxyProtocolHTTPS, networkpolicy.ProxyProtocolSOCKS5}
	if !reflect.DeepEqual(caps.ProxyProtocols, wantProtocols) {
		t.Fatalf("proxy protocols = %v", caps.ProxyProtocols)
	}
	for _, key := range []string{"globalDownloadLimit", "downloadLimit", "proxy", "userAgent", "customHeaders", "retryPolicy", "timeoutPolicy"} {
		if !caps.StartupOnly[key] {
			t.Errorf("%s must be startup-only for yt-dlp", key)
		}
	}
	if len(caps.StartupOnly) != 7 {
		t.Errorf("unexpected startup-only keys: %v", caps.StartupOnly)
	}
}

func TestRequiresFFmpegAndProcessing(t *testing.T) {
	e := NewEngine("yt-dlp", "")
	cases := []struct {
		j    *job.Job
		want bool
	}{
		{nil, false},
		{&job.Job{Type: job.TypeMedia}, true},
		{&job.Job{Type: job.TypeDownload}, false},
		{&job.Job{Type: job.TypeTorrent}, false},
		{&job.Job{}, false},
	}
	for _, tc := range cases {
		if got := RequiresFFmpeg(tc.j); got != tc.want {
			t.Errorf("RequiresFFmpeg(%+v) = %v, want %v", tc.j, got, tc.want)
		}
		if got := e.RequiresProcessing(tc.j); got != tc.want {
			t.Errorf("RequiresProcessing(%+v) = %v, want %v", tc.j, got, tc.want)
		}
	}
}

func TestEngine_AvailableResolution(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "yt-dlp-present.exe")
	if err := os.WriteFile(file, []byte("not executed"), 0o600); err != nil {
		t.Fatal(err)
	}
	var nilEngine *Engine
	cases := []struct {
		name string
		e    *Engine
		want bool
	}{
		{"nil engine", nilEngine, false},
		{"empty path", NewEngine("", ""), false},
		{"existing absolute file", NewEngine(file, ""), true},
		{"directory is not a binary", NewEngine(dir, ""), false},
		{"missing absolute file", NewEngine(filepath.Join(dir, "absent.exe"), ""), false},
		{"relative path with separator", NewEngine("no-such-dir/yt-dlp", ""), false},
		{"bare name not on PATH", NewEngine("godownloader-cov-no-such-tool-7f3a", ""), false},
	}
	for _, tc := range cases {
		if got := tc.e.Available(); got != tc.want {
			t.Errorf("%s: Available() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestEngine_PauseAndResumeAreUnsupported(t *testing.T) {
	e := NewEngine("yt-dlp", "")
	j := &job.Job{ID: "m1", Type: job.TypeMedia}
	if err := e.Pause(context.Background(), j); err == nil || err.Error() != "pause is not supported for media downloads" {
		t.Fatalf("Pause = %v", err)
	}
	if err := e.Resume(context.Background(), j); err == nil || err.Error() != "resume is not supported for media downloads" {
		t.Fatalf("Resume = %v", err)
	}
}

func TestEngine_CancelUnknownJobIsNoop(t *testing.T) {
	if err := NewEngine("yt-dlp", "").Cancel(context.Background(), &job.Job{ID: "never-started"}); err != nil {
		t.Fatalf("Cancel of an untracked job = %v, want nil", err)
	}
}

func TestEngine_StatusReflectsDownloadState(t *testing.T) {
	cases := []struct {
		name  string
		state *downloadState
		want  job.EngineStatus
	}{
		{"cancelled keeps candidate path", &downloadState{done: true, cancelled: true, err: "ignored",
			candidateOutputPath: "/w/cand.mp4", progress: progressInfo{Percent: 40}},
			job.EngineStatus{Status: job.StatusCancelled, Progress: 40, FileName: "cand.mp4", OutputPath: "/w/cand.mp4"}},
		{"failed prefers final path", &downloadState{done: true, err: "boom", finalOutputPath: "/w/final.mkv",
			candidateOutputPath: "/w/cand.mp4", progress: progressInfo{Percent: 12.5, TotalBytes: 80}},
			job.EngineStatus{Status: job.StatusFailed, Error: "boom", Progress: 12.5, FileName: "final.mkv", OutputPath: "/w/final.mkv"}},
		{"completed reports full size", &downloadState{done: true, finalOutputPath: "/w/done.mp4",
			progress: progressInfo{Percent: 97, TotalBytes: 900, DownloadedBytes: 850, Speed: 3}},
			job.EngineStatus{Status: job.StatusCompleted, Progress: 100, TotalBytes: 900, CompletedBytes: 900, FileName: "done.mp4", OutputPath: "/w/done.mp4"}},
		{"post-processing", &downloadState{postProc: true, candidateOutputPath: "/w/merge.mkv",
			progress: progressInfo{Percent: 99, TotalBytes: 1000, DownloadedBytes: 990, Speed: 7, ETASeconds: 1}},
			job.EngineStatus{Status: job.StatusProcessing, Progress: 99, TotalBytes: 1000, CompletedBytes: 990, FileName: "merge.mkv", OutputPath: "/w/merge.mkv"}},
		{"downloading without a path yet", &downloadState{
			progress: progressInfo{Percent: 30, TotalBytes: 1000, DownloadedBytes: 300, Speed: 50, ETASeconds: 14}},
			job.EngineStatus{Status: job.StatusDownloading, Progress: 30, TotalBytes: 1000, CompletedBytes: 300, SpeedBytesPerSecond: 50, ETASeconds: 14}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEngine("yt-dlp", "")
			e.downloads["j"] = tc.state
			got, err := e.Status(context.Background(), &job.Job{ID: "j"})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(*got, tc.want) {
				t.Fatalf("Status = %+v\nwant     %+v", *got, tc.want)
			}
		})
	}
	if _, err := NewEngine("yt-dlp", "").Status(context.Background(), &job.Job{ID: "ghost"}); err == nil ||
		err.Error() != "no active download for job ghost" {
		t.Fatalf("Status of an untracked job = %v", err)
	}
}

func TestEngine_StartRefusedDuringMaintenance(t *testing.T) {
	e := NewEngine(filepath.Join(t.TempDir(), "never-run.exe"), "")
	release, err := e.TryExclusive()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	id, err := e.Start(context.Background(), &job.Job{ID: "m", Type: job.TypeMedia, Source: "https://example.invalid/v"}, t.TempDir())
	if id != "" || !errors.Is(err, ErrExclusiveMaintenance) || !strings.HasPrefix(err.Error(), "cannot start media download: ") {
		t.Fatalf("Start during maintenance = (%q, %v)", id, err)
	}
	if _, err := e.Status(context.Background(), &job.Job{ID: "m"}); err == nil {
		t.Fatal("a refused start must not register a download")
	}
}

func TestEngine_StartRejectsInvalidSubtitleOptionsAndReleasesResources(t *testing.T) {
	e := NewEngine(filepath.Join(t.TempDir(), "never-run.exe"), "")
	auth := &mockAuthProvider{args: []string{"--cookies-from-browser", "firefox"}}
	e.SetAuthProvider(auth)
	j := &job.Job{ID: "subs", Type: job.TypeMedia, Source: "https://example.invalid/v", MediaInfo: &job.MediaInfo{
		SubtitleOptions: &job.SubtitleOptions{Languages: []string{"-exec"}},
	}}
	id, err := e.Start(context.Background(), j, t.TempDir())
	if id != "" || err == nil || err.Error() != "invalid subtitle options: invalid subtitle language code: cannot start with a dash" {
		t.Fatalf("Start = (%q, %v)", id, err)
	}
	if !auth.cleanupRan.Load() {
		t.Fatal("prepared auth material must be cleaned up when Start is rejected")
	}
	if e.InUse() {
		t.Fatal("usage reservation leaked by a rejected Start")
	}
	if _, err := e.Status(context.Background(), &job.Job{ID: "subs"}); err == nil {
		t.Fatal("a rejected start must not register a download")
	}
}

// ---- output path resolution -------------------------------------------------------------------------------------

func TestValidateFinalPath_Branches(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	media := write("media.mp4")
	for _, name := range []string{"video.mp4.part", "frag.YTDL", "x.tmp", "x.Temp", ".godownloader-workdir"} {
		write(name)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}

	ok := map[string]string{
		media:              media,
		`"` + media + `"`:  media,
		"'" + media + "'":  media,
		"  media.mp4  ":    media, // relative to the work dir
		"sub/../media.mp4": media,
	}
	for in, want := range ok {
		got, err := validateFinalPath(dir, in)
		if err != nil || got != want {
			t.Errorf("validateFinalPath(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}

	bad := map[string]string{
		"":                      "empty path",
		"   ":                   "empty path",
		"../outside.mp4":        "escapes work directory",
		"missing.mp4":           "file does not exist",
		"sub":                   "is not a regular file",
		"video.mp4.part":        "temporary or partial file",
		"frag.YTDL":             "temporary or partial file",
		"x.tmp":                 "temporary or partial file",
		"x.Temp":                "temporary or partial file",
		".godownloader-workdir": "temporary or partial file",
	}
	for in, want := range bad {
		if _, err := validateFinalPath(dir, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("validateFinalPath(%q) error = %v, want containing %q", in, err, want)
		}
	}

	if runtime.GOOS == "windows" {
		// Windows path APIs reject NUL bytes, which makes filepath.Abs fail.
		if _, err := validateFinalPath(dir+"\x00bad", "media.mp4"); err == nil || !strings.Contains(err.Error(), "failed to get abs workDir") {
			t.Errorf("NUL in work dir: %v", err)
		}
		if _, err := validateFinalPath(dir, "me\x00dia.mp4"); err == nil || !strings.Contains(err.Error(), "failed to get abs path") {
			t.Errorf("NUL in path: %v", err)
		}
	}
}

func TestDiscoverFinalMediaFile_Branches(t *testing.T) {
	if _, err := discoverFinalMediaFile(filepath.Join(t.TempDir(), "missing")); err == nil || !strings.Contains(err.Error(), "failed to read workDir") {
		t.Fatalf("missing dir: %v", err)
	}

	junk := map[string]string{"clip.webm.part": "p", "clip.ytdl": "y", "thumb.jpg": "j", "thumb.JPEG": "j", "a.png": "p",
		"a.webp": "w", "subs.en.vtt": "v", "subs.srt": "s", "subs.ass": "a", "meta.info.json": "{}", "d.description": "d",
		"notes.txt": "t", "x.lock": "l", "x.tmp": "t", "x.temp": "t", ".godownloader-workdir": "w", "empty.mp4": ""}
	fill := func(dir string, files map[string]string) {
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	onlyJunk := t.TempDir()
	fill(onlyJunk, junk)
	if err := os.Mkdir(filepath.Join(onlyJunk, "nested.mp4"), 0o700); err != nil { // directories are never candidates
		t.Fatal(err)
	}
	if _, err := discoverFinalMediaFile(onlyJunk); err == nil || !strings.Contains(err.Error(), "no plausible media output files found") {
		t.Fatalf("junk-only dir: %v", err)
	}

	one := t.TempDir()
	fill(one, junk)
	fill(one, map[string]string{"clip.webm": "media"})
	if got, err := discoverFinalMediaFile(one); err != nil || got != filepath.Join(one, "clip.webm") {
		t.Fatalf("single media = (%q, %v)", got, err)
	}

	two := t.TempDir()
	fill(two, map[string]string{"a.mp4": "1", "b.mkv": "2"})
	if _, err := discoverFinalMediaFile(two); err == nil || !strings.Contains(err.Error(), "multiple plausible media output files") {
		t.Fatalf("two media files: %v", err)
	}
}

// ---- output line handling ---------------------------------------------------------------------------------------

func TestHandleYTDLPLine_StateTransitions(t *testing.T) {
	e := NewEngine("yt-dlp", "")
	st := &downloadState{}

	e.handleYTDLPLine("j", st, "__GODOWNLOADER_FINAL_PATH__:/w/first.mp4", "stdout")
	e.handleYTDLPLine("j", st, "__GODOWNLOADER_FINAL_PATH__:/w/second.mp4", "stdout")
	if st.finalOutputPath != "/w/first.mp4" {
		t.Fatalf("the first authoritative final path must win, got %q", st.finalOutputPath)
	}

	e.handleYTDLPLine("j", st, "[download] Destination: /w/video.f137.mp4", "stdout")
	if st.candidateOutputPath != "/w/video.f137.mp4" {
		t.Fatalf("candidate = %q", st.candidateOutputPath)
	}

	e.handleYTDLPLine("j", st, "__GODOWNLOADER_PROGRESS__:80.0%|800|1000|1000|100|2", "stdout")
	// A second stream starts lower but has transferred more bytes than the first stream had.
	e.handleYTDLPLine("j", st, "__GODOWNLOADER_PROGRESS__:10.0%|5000|50000|50000|300|9", "stdout")
	want := progressInfo{Percent: 80, TotalBytes: 1000, DownloadedBytes: 5000, Speed: 300, ETASeconds: 9}
	if st.progress != want {
		t.Fatalf("progress after secondary stream = %+v, want %+v", st.progress, want)
	}

	e.handleYTDLPLine("j", st, `[Merger] Merging formats into "/w/merged.mkv"`, "stdout")
	if !st.postProc || st.candidateOutputPath != "/w/merged.mkv" {
		t.Fatalf("merger line must enter post-processing and update the candidate: %+v", st)
	}
	e.handleYTDLPLine("j", st, "__GODOWNLOADER_PROGRESS__:100.0%|1|1|1|1|0", "stdout")
	if st.progress != want {
		t.Fatalf("progress must freeze during post-processing, got %+v", st.progress)
	}
}

func TestHandleYTDLPLine_DebugLogging(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	e := NewEngine("yt-dlp", "")
	st := &downloadState{}
	e.handleYTDLPLine("j-quiet", st, "__GODOWNLOADER_PROGRESS__:5.0%|5|100|100|1|9", "stdout")
	if strings.Contains(buf.String(), "[ytdlp debug") {
		t.Fatalf("debug output without GODOWNLOADER_DEBUG_YTDLP_PROGRESS: %q", buf.String())
	}

	t.Setenv("GODOWNLOADER_DEBUG_YTDLP_PROGRESS", "1")
	e.handleYTDLPLine("j-dbg", st, "__GODOWNLOADER_PROGRESS__:50.0%|500|1000|1000|10|5", "stderr")
	out := buf.String()
	if !strings.Contains(out, "[ytdlp debug stderr job=j-dbg] __GODOWNLOADER_PROGRESS__:50.0%|500|1000|1000|10|5") {
		t.Fatalf("raw line not logged: %q", out)
	}
	if !strings.Contains(out, "[ytdlp debug parsed job=j-dbg] percent=50.0% dl=500 total=1000 speed=10 eta=5") {
		t.Fatalf("parsed progress not logged: %q", out)
	}
}
