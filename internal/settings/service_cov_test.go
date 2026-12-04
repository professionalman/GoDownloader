package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"downloader/internal/networkpolicy"
	"downloader/internal/securestore"
)

// ---------------------------------------------------------------------------
// fakes
// ---------------------------------------------------------------------------

type covRepo struct {
	vals   map[string]string
	getErr map[string]error
	setErr map[string]error
}

func newCovRepo() *covRepo {
	return &covRepo{vals: map[string]string{}, getErr: map[string]error{}, setErr: map[string]error{}}
}

func (r *covRepo) Get(_ context.Context, key string) (string, error) {
	if err := r.getErr[key]; err != nil {
		return "", err
	}
	return r.vals[key], nil
}

func (r *covRepo) Set(_ context.Context, key, value string) error {
	if err := r.setErr[key]; err != nil {
		return err
	}
	r.vals[key] = value
	return nil
}

// covSecrets is an in-memory securestore.Repository with per-operation, per-field error injection.
type covSecrets struct {
	data map[string][]byte
	errs map[string]error // key: "<op>:<scope>/<owner>/<field>", op in get,set,del,has
}

func newCovSecrets() *covSecrets {
	return &covSecrets{data: map[string][]byte{}, errs: map[string]error{}}
}

func k3(s, o, f string) string { return s + "/" + o + "/" + f }

func (c *covSecrets) fail(op, scope, owner, field string, err error) {
	c.errs[op+":"+k3(scope, owner, field)] = err
}

func (c *covSecrets) GetSecret(_ context.Context, s, o, f string) ([]byte, error) {
	if err := c.errs["get:"+k3(s, o, f)]; err != nil {
		return nil, err
	}
	return c.data[k3(s, o, f)], nil
}
func (c *covSecrets) SetSecret(_ context.Context, s, o, f string, v []byte) error {
	if err := c.errs["set:"+k3(s, o, f)]; err != nil {
		return err
	}
	c.data[k3(s, o, f)] = v
	return nil
}
func (c *covSecrets) DeleteSecret(_ context.Context, s, o, f string) error {
	if err := c.errs["del:"+k3(s, o, f)]; err != nil {
		return err
	}
	delete(c.data, k3(s, o, f))
	return nil
}
func (c *covSecrets) HasSecret(_ context.Context, s, o, f string) (bool, error) {
	if err := c.errs["has:"+k3(s, o, f)]; err != nil {
		return false, err
	}
	_, ok := c.data[k3(s, o, f)]
	return ok, nil
}
func (c *covSecrets) CountSecrets(context.Context) (int, error) { return len(c.data), nil }
func (c *covSecrets) GetAllSecrets(context.Context) ([]securestore.EncryptedRecord, error) {
	return nil, nil
}

var covEnvVars = []string{
	"QBIT_URL", "QBIT_USERNAME", "QBIT_PASSWORD",
	"GLOBAL_DOWNLOAD_LIMIT_BYTES_PER_SECOND", "DEFAULT_TORRENT_DOWNLOAD_LIMIT_BYTES_PER_SECOND",
	"DEFAULT_TORRENT_UPLOAD_LIMIT_BYTES_PER_SECOND", "DEFAULT_USER_AGENT", "DEFAULT_PROXY_MODE",
	"DEFAULT_PROXY_PROTOCOL", "DEFAULT_PROXY_HOST", "DEFAULT_PROXY_USERNAME", "DEFAULT_PROXY_PORT",
	"DEFAULT_NO_PROXY", "DEFAULT_PROXY_PASSWORD", "DEFAULT_MAX_ATTEMPTS", "DEFAULT_RETRY_WAIT_SECONDS",
	"DEFAULT_CONNECT_TIMEOUT_SECONDS", "DEFAULT_REQUEST_TIMEOUT_SECONDS", "DEFAULT_ARIA2_SPLIT",
	"DEFAULT_ARIA2_MAX_CONNECTIONS_PER_SERVER", "DEFAULT_ARIA2_MIN_SPLIT_SIZE_BYTES", "TRACKER_AUTO_APPLY",
	"MANAGE_QBIT_GLOBAL_NETWORK_SETTINGS", "DEFAULT_SEEDING_MODE", "DEFAULT_SEED_RATIO",
	"DEFAULT_SEED_TIME_SECONDS", "MAX_CONCURRENT_DOWNLOADS", "DOWNLOAD_DIR", "TEMP_DIR",
	"MIN_FREE_SPACE_BYTES", "DEFAULT_CONFLICT_POLICY",
}

type covEnv struct {
	repo    *covRepo
	secrets *covSecrets
	store   *securestore.Store
	svc     *SettingsService
	dir     string
}

func newCovEnv(t *testing.T, withSecrets bool) *covEnv {
	t.Helper()
	for _, k := range covEnvVars {
		t.Setenv(k, "")
	}
	e := &covEnv{repo: newCovRepo(), secrets: newCovSecrets(), dir: t.TempDir()}
	if withSecrets {
		c, err := securestore.NewCipher(bytes.Repeat([]byte{0x42}, 32))
		if err != nil {
			t.Fatal(err)
		}
		e.store = securestore.NewStore(e.secrets, c)
		e.svc = NewSettingsService(e.repo, e.dir, e.dir, e.store)
	} else {
		e.svc = NewSettingsService(e.repo, e.dir, e.dir)
	}
	return e
}

// unavailableStore returns a store whose cipher has no key.
func (e *covEnv) useUnavailableStore() {
	e.store = securestore.NewStore(e.secrets, &securestore.Cipher{})
	e.svc.secrets = e.store
}

func ptr[T any](v T) *T { return &v }

func mustErrContain(t *testing.T, err error, sub string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), sub) {
		t.Fatalf("err = %v, want containing %q", err, sub)
	}
}

// jsonReq builds an UpdateSettingsRequest from JSON, which is far less verbose than the anonymous structs.
func jsonReq(t *testing.T, s string) *UpdateSettingsRequest {
	t.Helper()
	var r UpdateSettingsRequest
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		t.Fatalf("bad request JSON: %v", err)
	}
	return &r
}

var errBoom = errors.New("boom")

// ---------------------------------------------------------------------------
// construction / qBittorrent credentials
// ---------------------------------------------------------------------------

func TestCov_NewSettingsServiceFallbacks(t *testing.T) {
	svc := NewSettingsService(newCovRepo(), "", "")
	wantDL, _ := filepath.Abs(FallbackDownloadDir)
	wantData, _ := filepath.Abs(FallbackDataDir)
	if svc.fallbackDownloadDir != wantDL || svc.fallbackDataDir != wantData || svc.secrets != nil {
		t.Fatalf("got %q %q %v", svc.fallbackDownloadDir, svc.fallbackDataDir, svc.secrets)
	}
}

func TestCov_GetEffectiveQBitCredentials(t *testing.T) {
	ctx := context.Background()

	t.Run("invalid env URL", func(t *testing.T) {
		e := newCovEnv(t, false)
		t.Setenv("QBIT_URL", "ftp://x")
		_, _, _, err := e.svc.GetEffectiveQBitCredentials(ctx)
		mustErrContain(t, err, "invalid QBIT_URL environment override")
	})
	t.Run("persisted URL read error", func(t *testing.T) {
		e := newCovEnv(t, false)
		e.repo.getErr[KeyQBitURL] = errBoom
		_, _, _, err := e.svc.GetEffectiveQBitCredentials(ctx)
		if !errors.Is(err, errBoom) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("invalid persisted URL", func(t *testing.T) {
		e := newCovEnv(t, false)
		e.repo.vals[KeyQBitURL] = "http://"
		_, _, _, err := e.svc.GetEffectiveQBitCredentials(ctx)
		mustErrContain(t, err, "invalid persisted qbittorrent_url")
	})
	t.Run("invalid programmatic fallback URL", func(t *testing.T) {
		e := newCovEnv(t, false)
		_, _, _, err := e.svc.GetEffectiveQBitCredentials(ctx, QBitFallback{URL: "nope"})
		mustErrContain(t, err, "invalid programmatic qBittorrent URL fallback")
	})
	t.Run("username read error", func(t *testing.T) {
		e := newCovEnv(t, false)
		e.repo.getErr[KeyQBitUsername] = errBoom
		_, _, _, err := e.svc.GetEffectiveQBitCredentials(ctx)
		if !errors.Is(err, errBoom) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("protected password read error", func(t *testing.T) {
		e := newCovEnv(t, true)
		e.secrets.data[k3(SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass)] = []byte("x")
		e.secrets.fail("get", SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass, errBoom)
		_, _, _, err := e.svc.GetEffectiveQBitCredentials(ctx)
		mustErrContain(t, err, "retrieve protected qbittorrent_password")
	})
	t.Run("fallbacks without secret store", func(t *testing.T) {
		e := newCovEnv(t, false)
		u, n, p, err := e.svc.GetEffectiveQBitCredentials(ctx, QBitFallback{URL: "http://127.0.0.1:9/", Username: "fbuser", Password: "fbpass"})
		if err != nil || u != "http://127.0.0.1:9" || n != "fbuser" || p != "fbpass" {
			t.Fatalf("got %q %q %q %v", u, n, p, err)
		}
	})
	t.Run("store without secret uses fallback password", func(t *testing.T) {
		e := newCovEnv(t, true)
		_, _, p, err := e.svc.GetEffectiveQBitCredentials(ctx, QBitFallback{Password: "fb"})
		if err != nil || p != "fb" {
			t.Fatalf("got %q %v", p, err)
		}
	})
	t.Run("defaults", func(t *testing.T) {
		e := newCovEnv(t, false)
		u, n, p, err := e.svc.GetEffectiveQBitCredentials(ctx, QBitFallback{URL: DefaultQBitURL, Username: DefaultQBitUsername})
		if err != nil || u != DefaultQBitURL || n != DefaultQBitUsername || p != "" {
			t.Fatalf("got %q %q %q %v", u, n, p, err)
		}
	})
}

// ---------------------------------------------------------------------------
// GetSettings / power settings
// ---------------------------------------------------------------------------

func TestCov_GetSettingsPersistedAndEnv(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, false)
	dl := filepath.Join(e.dir, "persisted-dl")
	tmp := filepath.Join(e.dir, "persisted-tmp")
	e.repo.vals[KeyMaxConcurrentDownloads] = "7"
	e.repo.vals[KeyDefaultDownloadDirectory] = dl
	e.repo.vals[KeyTemporaryDirectory] = tmp
	e.repo.vals[KeyMinimumFreeSpaceBytes] = "42"
	e.repo.vals[KeyDefaultConflictPolicy] = "overwrite"
	e.repo.vals[KeyQBitURL] = "http://127.0.0.1:1234"
	e.repo.vals[KeyQBitUsername] = "persisted"

	st, err := e.svc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Queue.MaxConcurrentDownloads != 7 || st.Queue.EffectiveMaxConcurrentDownloads != 7 || st.Queue.EnvironmentOverride {
		t.Errorf("queue = %+v", st.Queue)
	}
	s := st.Storage
	if s.DefaultDownloadDirectory != dl || s.EffectiveDefaultDownloadDirectory != dl || s.TemporaryDirectory != tmp ||
		s.MinimumFreeSpaceBytes != 42 || s.DefaultConflictPolicy != "overwrite" || s.Overrides != (StorageOverrides{}) {
		t.Errorf("storage = %+v", s)
	}
	if st.QBittorrent.URL != "http://127.0.0.1:1234" || st.QBittorrent.Username != "persisted" || st.QBittorrent.HasPassword {
		t.Errorf("qbit = %+v", st.QBittorrent)
	}

	envDL := filepath.Join(e.dir, "env-dl")
	envTmp := filepath.Join(e.dir, "env-tmp")
	t.Setenv("MAX_CONCURRENT_DOWNLOADS", "11")
	t.Setenv("DOWNLOAD_DIR", envDL)
	t.Setenv("TEMP_DIR", envTmp)
	t.Setenv("MIN_FREE_SPACE_BYTES", "99")
	t.Setenv("DEFAULT_CONFLICT_POLICY", "FAIL")
	t.Setenv("QBIT_URL", "http://127.0.0.1:5555")
	t.Setenv("QBIT_USERNAME", "envuser")
	t.Setenv("QBIT_PASSWORD", "envpass")
	st, err = e.svc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Queue.MaxConcurrentDownloads != 7 || st.Queue.EffectiveMaxConcurrentDownloads != 11 || !st.Queue.EnvironmentOverride {
		t.Errorf("queue env = %+v", st.Queue)
	}
	s = st.Storage
	if s.EffectiveDefaultDownloadDirectory != envDL || s.EffectiveTemporaryDirectory != envTmp ||
		s.EffectiveMinimumFreeSpaceBytes != 99 || s.EffectiveDefaultConflictPolicy != "fail" ||
		s.Overrides != (StorageOverrides{true, true, true, true}) {
		t.Errorf("storage env = %+v", s)
	}
	q := st.QBittorrent
	if q.URL != "http://127.0.0.1:5555" || q.Username != "envuser" || !q.HasPassword ||
		!q.URLEnvironmentOverride || !q.UsernameEnvironmentOverride || !q.PasswordEnvironmentOverride {
		t.Errorf("qbit env = %+v", q)
	}
}

func TestCov_GetSettingsIgnoresInvalidValues(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, false)
	e.repo.vals[KeyMaxConcurrentDownloads] = "999"
	e.repo.vals[KeyMinimumFreeSpaceBytes] = "-5"
	t.Setenv("MAX_CONCURRENT_DOWNLOADS", "0")
	t.Setenv("MIN_FREE_SPACE_BYTES", "abc")
	t.Setenv("DEFAULT_CONFLICT_POLICY", "explode")
	st, err := e.svc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Queue.MaxConcurrentDownloads != DefaultMaxConcurrent || st.Queue.EnvironmentOverride {
		t.Errorf("queue = %+v", st.Queue)
	}
	if st.Storage.MinimumFreeSpaceBytes != DefaultMinFreeSpace || st.Storage.Overrides.MinimumFreeSpaceBytes ||
		st.Storage.EffectiveDefaultConflictPolicy != DefaultConflictPolicy || st.Storage.Overrides.DefaultConflictPolicy {
		t.Errorf("storage = %+v", st.Storage)
	}
	if st.Storage.TemporaryDirectory != filepath.Join(e.dir, "tmp") {
		t.Errorf("temp dir default = %q", st.Storage.TemporaryDirectory)
	}
}

func TestCov_PowerSettingsPersistedDefaultsFilled(t *testing.T) {
	ctx := context.Background()
	cases := []struct{ name, raw string }{
		{"invalid json", "{not json"},
		{"empty structures", `{"network":{},"torrent":{}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newCovEnv(t, false)
			e.repo.vals[KeyV07PowerSettings] = c.raw
			st, err := e.svc.GetSettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if st.Network.Proxy.Mode != networkpolicy.ProxyModeDisabled ||
				st.Network.DirectConnections != (networkpolicy.DirectConnectionPolicy{Split: 5, MaxConnectionsPerServer: 1, MinSplitSizeBytes: 20 << 20}) ||
				st.Torrent.SeedingPolicy.Mode != networkpolicy.SeedingModeNone {
				t.Errorf("defaults not filled: %+v %+v", st.Network, st.Torrent)
			}
		})
	}
}

func TestCov_PowerSettingsEnvOverridesApplied(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, true)
	env := map[string]string{
		"GLOBAL_DOWNLOAD_LIMIT_BYTES_PER_SECOND":          "1000",
		"DEFAULT_TORRENT_DOWNLOAD_LIMIT_BYTES_PER_SECOND": "2000",
		"DEFAULT_TORRENT_UPLOAD_LIMIT_BYTES_PER_SECOND":   "3000",
		"DEFAULT_USER_AGENT":                              "CovAgent/1",
		"DEFAULT_PROXY_MODE":                              "CUSTOM",
		"DEFAULT_PROXY_PROTOCOL":                          "SOCKS5",
		"DEFAULT_PROXY_HOST":                              "proxy.local",
		"DEFAULT_PROXY_USERNAME":                          "pu",
		"DEFAULT_PROXY_PORT":                              "1080",
		"DEFAULT_NO_PROXY":                                "a.local,b.local",
		"DEFAULT_PROXY_PASSWORD":                          "envsecret",
		"DEFAULT_MAX_ATTEMPTS":                            "4",
		"DEFAULT_RETRY_WAIT_SECONDS":                      "6",
		"DEFAULT_CONNECT_TIMEOUT_SECONDS":                 "7",
		"DEFAULT_REQUEST_TIMEOUT_SECONDS":                 "8",
		"DEFAULT_ARIA2_SPLIT":                             "9",
		"DEFAULT_ARIA2_MAX_CONNECTIONS_PER_SERVER":        "10",
		"DEFAULT_ARIA2_MIN_SPLIT_SIZE_BYTES":              "2097152",
		"TRACKER_AUTO_APPLY":                              "true",
		"MANAGE_QBIT_GLOBAL_NETWORK_SETTINGS":             "true",
		"DEFAULT_SEEDING_MODE":                            "ratio_or_duration",
		"DEFAULT_SEED_RATIO":                              "1.5",
		"DEFAULT_SEED_TIME_SECONDS":                       "3600",
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	st, err := e.svc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nw, tor := st.Network, st.Torrent
	if nw.GlobalDownloadLimitBytesPerSecond != 1000 || tor.DownloadLimitBytesPerSecond != 2000 || tor.UploadLimitBytesPerSecond != 3000 {
		t.Errorf("bandwidth = %d %d %d", nw.GlobalDownloadLimitBytesPerSecond, tor.DownloadLimitBytesPerSecond, tor.UploadLimitBytesPerSecond)
	}
	if nw.UserAgent != "CovAgent/1" {
		t.Errorf("UA = %q", nw.UserAgent)
	}
	p := nw.Proxy
	if p.Mode != networkpolicy.ProxyModeCustom || p.Protocol != networkpolicy.ProxyProtocolSOCKS5 || p.Host != "proxy.local" ||
		p.Port != 1080 || p.Username != "pu" || len(p.NoProxy) != 2 || !p.HasPassword || p.SecretSource != "environment" {
		t.Errorf("proxy = %+v", p)
	}
	if nw.RetryPolicy != (networkpolicy.RetryPolicy{MaxAttempts: 4, RetryWaitSeconds: 6}) ||
		nw.TimeoutPolicy != (networkpolicy.TimeoutPolicy{ConnectTimeoutSeconds: 7, RequestTimeoutSeconds: 8}) ||
		nw.DirectConnections != (networkpolicy.DirectConnectionPolicy{Split: 9, MaxConnectionsPerServer: 10, MinSplitSizeBytes: 2097152}) {
		t.Errorf("retry/timeout/direct = %+v %+v %+v", nw.RetryPolicy, nw.TimeoutPolicy, nw.DirectConnections)
	}
	if !tor.ApplyTrackerSubscriptionsToNewTorrents {
		t.Error("tracker auto apply not applied")
	}
	if tor.ManageQBitGlobalNetworkSettings {
		t.Error("ManageQBitGlobalNetworkSettings must always be forced false in shared mode")
	}
	sp := tor.SeedingPolicy
	if sp.Mode != networkpolicy.SeedingModeRatioOrDuration || sp.RatioLimit == nil || *sp.RatioLimit != 1.5 ||
		sp.TimeLimitSeconds == nil || *sp.TimeLimitSeconds != 3600 {
		t.Errorf("seeding = %+v", sp)
	}
	wantOverrides := []string{
		"network.globalDownloadLimitBytesPerSecond", "torrent.downloadLimitBytesPerSecond", "torrent.uploadLimitBytesPerSecond",
		"network.userAgent", "network.proxy", "network.proxyPassword", "network.retryPolicy.maxAttempts",
		"network.retryPolicy.retryWaitSeconds", "network.timeoutPolicy.connectTimeoutSeconds",
		"network.timeoutPolicy.requestTimeoutSeconds", "network.directConnections.split",
		"network.directConnections.maxConnectionsPerServer", "network.directConnections.minSplitSizeBytes",
		"torrent.applyTrackerSubscriptionsToNewTorrents", "torrent.manageQBitGlobalNetworkSettings", "torrent.seedingPolicy",
	}
	for _, k := range wantOverrides {
		if !st.Overrides[k] {
			t.Errorf("override %q not reported", k)
		}
	}
	if len(st.ApplicationResults) != 0 {
		t.Errorf("unexpected warnings: %+v", st.ApplicationResults)
	}
}

func TestCov_PowerSettingsInvalidEnvWarnings(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, false)
	bad := map[string]string{
		"GLOBAL_DOWNLOAD_LIMIT_BYTES_PER_SECOND": "-1",
		"DEFAULT_PROXY_MODE":                     "custom", // no host -> invalid
		"DEFAULT_MAX_ATTEMPTS":                   "101",
		"DEFAULT_ARIA2_MIN_SPLIT_SIZE_BYTES":     "5",
		"TRACKER_AUTO_APPLY":                     "maybe",
		"MANAGE_QBIT_GLOBAL_NETWORK_SETTINGS":    "perhaps",
		"DEFAULT_SEEDING_MODE":                   "ratio", // no ratio -> invalid
		"DEFAULT_SEED_RATIO":                     "abc",
		"DEFAULT_SEED_TIME_SECONDS":              "xyz",
	}
	for k, v := range bad {
		t.Setenv(k, v)
	}
	st, err := e.svc.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantTargets := map[string]bool{
		"network.globalDownloadLimitBytesPerSecond": true,
		"network.proxy":                                  true,
		"network.retryPolicy.maxAttempts":                true,
		"network.directConnections.minSplitSizeBytes":    true,
		"torrent.applyTrackerSubscriptionsToNewTorrents": true,
		"torrent.manageQBitGlobalNetworkSettings":        true,
		"torrent.seedingPolicy":                          true,
	}
	got := map[string]bool{}
	for _, r := range st.ApplicationResults {
		if r.Status != "ignored" || r.Code != "INVALID_ENVIRONMENT_OVERRIDE" {
			t.Errorf("bad result %+v", r)
		}
		for _, v := range bad {
			if v != "" && len(v) > 3 && strings.Contains(r.Message, v) {
				t.Errorf("warning echoes invalid value: %q", r.Message)
			}
		}
		got[r.Target] = true
	}
	for k := range wantTargets {
		if !got[k] {
			t.Errorf("missing warning for %s (got %v)", k, got)
		}
	}
	if len(st.Overrides) != 0 {
		t.Errorf("invalid values must not register overrides: %v", st.Overrides)
	}
	if st.Network.Proxy.Mode != networkpolicy.ProxyModeDisabled || st.Torrent.SeedingPolicy.Mode != networkpolicy.SeedingModeNone {
		t.Errorf("invalid env changed policy: %+v %+v", st.Network.Proxy, st.Torrent.SeedingPolicy)
	}
}

func TestCov_PowerSettingsEncryptedProxyPasswordFlag(t *testing.T) {
	e := newCovEnv(t, true)
	if err := e.store.Put(context.Background(), "settings", "global", "proxy_password", "pw"); err != nil {
		t.Fatal(err)
	}
	st, err := e.svc.GetSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Network.Proxy.HasPassword || st.Network.Proxy.SecretSource != "encrypted" {
		t.Errorf("proxy = %+v", st.Network.Proxy)
	}
}

// ---------------------------------------------------------------------------
// UpdatePowerSettings
// ---------------------------------------------------------------------------

func TestCov_UpdatePowerSettingsAppliesAllFields(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, true)
	req := jsonReq(t, `{
		"network":{
			"globalDownloadLimitBytesPerSecond":500,
			"proxy":{"mode":"custom","protocol":"http","host":"p.local","port":3128},
			"proxyPassword":"pp",
			"userAgent":"  UA/2  ",
			"httpHeaders":[{"name":"X-Plain","value":"v"},{"name":"Authorization","value":"Bearer t"}],
			"retryPolicy":{"maxAttempts":3,"retryWaitSeconds":2},
			"timeoutPolicy":{"connectTimeoutSeconds":5,"requestTimeoutSeconds":6},
			"directConnections":{"split":4,"maxConnectionsPerServer":2,"minSplitSizeBytes":1048576}
		},
		"torrent":{
			"downloadLimitBytesPerSecond":10,"uploadLimitBytesPerSecond":20,
			"seedingPolicy":{"mode":"duration","timeLimitSeconds":60},
			"applyTrackerSubscriptionsToNewTorrents":true,
			"manageQBitGlobalNetworkSettings":true
		},
		"qbittorrent":{"url":"http://127.0.0.1:7777/","username":"  bob  ","password":"qpw"}
	}`)
	st, err := e.svc.UpdatePowerSettings(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	nw := st.Network
	if nw.GlobalDownloadLimitBytesPerSecond != 500 || nw.UserAgent != "UA/2" || nw.Proxy.Host != "p.local" ||
		!nw.Proxy.HasPassword || nw.Proxy.SecretSource != "encrypted" {
		t.Errorf("network = %+v", nw)
	}
	if len(nw.HTTPHeaders) != 2 || nw.HTTPHeaders[1].Value != "" || !nw.HTTPHeaders[1].HasValue || !nw.HTTPHeaders[1].Sensitive {
		t.Errorf("headers = %+v", nw.HTTPHeaders)
	}
	if nw.HTTPHeaders[0].Value != "v" {
		t.Errorf("plain header value lost: %+v", nw.HTTPHeaders[0])
	}
	if nw.RetryPolicy.MaxAttempts != 3 || nw.TimeoutPolicy.RequestTimeoutSeconds != 6 || nw.DirectConnections.Split != 4 {
		t.Errorf("policies = %+v %+v %+v", nw.RetryPolicy, nw.TimeoutPolicy, nw.DirectConnections)
	}
	tor := st.Torrent
	if tor.DownloadLimitBytesPerSecond != 10 || tor.UploadLimitBytesPerSecond != 20 ||
		tor.SeedingPolicy.Mode != networkpolicy.SeedingModeDuration || !tor.ApplyTrackerSubscriptionsToNewTorrents ||
		tor.ManageQBitGlobalNetworkSettings {
		t.Errorf("torrent = %+v", tor)
	}
	if e.repo.vals[KeyQBitURL] != "http://127.0.0.1:7777" || e.repo.vals[KeyQBitUsername] != "bob" {
		t.Errorf("qbit persisted = %q %q", e.repo.vals[KeyQBitURL], e.repo.vals[KeyQBitUsername])
	}
	if !st.QBittorrent.HasPassword {
		t.Error("qbit password not stored")
	}
	for _, field := range []string{"proxy_password", "header:authorization", SecretFieldQBitPass} {
		v, err := e.store.Get(ctx, "settings", "global", field)
		if err != nil || v == "" {
			t.Errorf("secret %s = %q, %v", field, v, err)
		}
	}
	if strings.Contains(e.repo.vals[KeyV07PowerSettings], "Bearer t") || strings.Contains(e.repo.vals[KeyV07PowerSettings], "pp\"") {
		t.Errorf("plaintext secret persisted: %s", e.repo.vals[KeyV07PowerSettings])
	}

	// A proxy update without a password keeps the existing password flag; a sensitive header
	// without a value reports HasValue from the store.
	st, err = e.svc.UpdatePowerSettings(ctx, jsonReq(t, `{"network":{
		"proxy":{"mode":"custom","protocol":"http","host":"p2.local","port":3128},
		"httpHeaders":[{"name":"Authorization"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !st.Network.Proxy.HasPassword || st.Network.Proxy.Host != "p2.local" {
		t.Errorf("proxy after update = %+v", st.Network.Proxy)
	}
	if !st.Network.HTTPHeaders[0].HasValue {
		t.Errorf("header HasValue lost: %+v", st.Network.HTTPHeaders)
	}

	// Clearing secrets.
	st, err = e.svc.UpdatePowerSettings(ctx, jsonReq(t, `{"network":{"clearProxyPassword":true,
		"httpHeaders":[{"name":"Authorization","clearValue":true}]},
		"qbittorrent":{"clearPassword":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if st.Network.Proxy.HasPassword || st.Network.HTTPHeaders[0].HasValue || st.QBittorrent.HasPassword {
		t.Errorf("secrets not cleared: %+v %+v %+v", st.Network.Proxy, st.Network.HTTPHeaders, st.QBittorrent)
	}
	if len(e.secrets.data) != 0 {
		t.Errorf("secret rows remain: %v", e.secrets.data)
	}
}

func TestCov_UpdatePowerSettingsValidationErrors(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		body string
		want string
	}{
		{"invalid proxy", `{"network":{"proxy":{"mode":"bogus"}}}`, "invalid proxy mode"},
		{"negative torrent download", `{"torrent":{"downloadLimitBytesPerSecond":-1}}`, "bandwidth limit"},
		{"negative torrent upload", `{"torrent":{"uploadLimitBytesPerSecond":-1}}`, "bandwidth limit"},
		{"invalid seeding", `{"torrent":{"seedingPolicy":{"mode":"forever"}}}`, "invalid seeding mode"},
		{"invalid qbit url", `{"qbittorrent":{"url":"ftp://x"}}`, "scheme must be http or https"},
		{"empty qbit username", `{"qbittorrent":{"username":"   "}}`, "username cannot be empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newCovEnv(t, true)
			_, err := e.svc.UpdatePowerSettings(ctx, jsonReq(t, c.body))
			mustErrContain(t, err, c.want)
			if _, ok := e.repo.vals[KeyV07PowerSettings]; ok {
				t.Error("settings persisted despite validation failure")
			}
		})
	}
}

func TestCov_UpdatePowerSettingsSecretFailures(t *testing.T) {
	ctx := context.Background()
	type setup func(e *covEnv)
	cases := []struct {
		name  string
		setup setup
		body  string
		want  error
		sub   string
	}{
		{"GetSettings fails", func(e *covEnv) {
			e.secrets.fail("has", SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass, errBoom)
		}, `{}`, errBoom, ""},
		{"clear proxy password delete fails", func(e *covEnv) {
			e.secrets.fail("del", "settings", "global", "proxy_password", errBoom)
		}, `{"network":{"clearProxyPassword":true}}`, errBoom, ""},
		{"proxy password without usable store", func(e *covEnv) { e.useUnavailableStore() },
			`{"network":{"proxyPassword":"x"}}`, securestore.ErrUnavailable, ""},
		{"proxy password put fails", func(e *covEnv) {
			e.secrets.fail("set", "settings", "global", "proxy_password", errBoom)
		}, `{"network":{"proxyPassword":"x"}}`, errBoom, ""},
		{"clear sensitive header delete fails", func(e *covEnv) {
			e.secrets.fail("del", "settings", "global", "header:cookie", errBoom)
		}, `{"network":{"httpHeaders":[{"name":"Cookie","clearValue":true}]}}`, errBoom, ""},
		{"sensitive header without usable store", func(e *covEnv) { e.useUnavailableStore() },
			`{"network":{"httpHeaders":[{"name":"Cookie","value":"c"}]}}`, securestore.ErrUnavailable, ""},
		{"sensitive header put fails", func(e *covEnv) {
			e.secrets.fail("set", "settings", "global", "header:cookie", errBoom)
		}, `{"network":{"httpHeaders":[{"name":"Cookie","value":"c"}]}}`, errBoom, ""},
		{"qbit url persist fails", func(e *covEnv) { e.repo.setErr[KeyQBitURL] = errBoom },
			`{"qbittorrent":{"url":"http://127.0.0.1:1"}}`, errBoom, "persist qbittorrent_url"},
		{"qbit username persist fails", func(e *covEnv) { e.repo.setErr[KeyQBitUsername] = errBoom },
			`{"qbittorrent":{"username":"u"}}`, errBoom, "persist qbittorrent_username"},
		{"qbit clear without usable store", func(e *covEnv) { e.useUnavailableStore() },
			`{"qbittorrent":{"clearPassword":true}}`, securestore.ErrUnavailable, ""},
		{"qbit clear delete fails", func(e *covEnv) {
			e.secrets.fail("del", SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass, errBoom)
		}, `{"qbittorrent":{"clearPassword":true}}`, errBoom, ""},
		{"qbit password without usable store", func(e *covEnv) { e.useUnavailableStore() },
			`{"qbittorrent":{"password":"p"}}`, securestore.ErrUnavailable, ""},
		{"qbit password put fails", func(e *covEnv) {
			e.secrets.fail("set", SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass, errBoom)
		}, `{"qbittorrent":{"password":"p"}}`, errBoom, ""},
		{"power settings persist fails", func(e *covEnv) { e.repo.setErr[KeyV07PowerSettings] = errBoom },
			`{}`, errBoom, "persist V0.7 settings"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newCovEnv(t, true)
			c.setup(e)
			_, err := e.svc.UpdatePowerSettings(ctx, jsonReq(t, c.body))
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if c.sub != "" {
				mustErrContain(t, err, c.sub)
			}
		})
	}
}

func TestCov_UpdatePowerSettingsWithoutStore(t *testing.T) {
	// Without a secret store, clearing passwords is a no-op that still succeeds.
	e := newCovEnv(t, false)
	st, err := e.svc.UpdatePowerSettings(context.Background(), jsonReq(t,
		`{"network":{"clearProxyPassword":true,"httpHeaders":[{"name":"Cookie","clearValue":true},{"name":"X-Api-Key"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if st.Network.Proxy.HasPassword || len(st.Network.HTTPHeaders) != 2 || st.Network.HTTPHeaders[0].HasValue {
		t.Errorf("network = %+v", st.Network)
	}
}

// ---------------------------------------------------------------------------
// ValidateUpdate
// ---------------------------------------------------------------------------

func TestCov_ValidateUpdate(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		body        string
		noStore     bool
		unavailable bool
		want        string
		wantErr     error
	}{
		{"empty request ok", `{}`, false, false, "", nil},
		{"queue too low", `{"queue":{"maxConcurrentDownloads":0}}`, false, false, "between 1 and 20", nil},
		{"queue too high", `{"queue":{"maxConcurrentDownloads":21}}`, false, false, "between 1 and 20", nil},
		{"queue ok", `{"queue":{"maxConcurrentDownloads":5}}`, false, false, "", nil},
		{"empty download dir", `{"storage":{"defaultDownloadDirectory":"  "}}`, false, false, "defaultDownloadDirectory cannot be empty", nil},
		{"empty temp dir", `{"storage":{"temporaryDirectory":""}}`, false, false, "temporaryDirectory cannot be empty", nil},
		{"negative free space", `{"storage":{"minimumFreeSpaceBytes":-1}}`, false, false, "cannot be negative", nil},
		{"bad conflict policy", `{"storage":{"defaultConflictPolicy":"merge"}}`, false, false, "must be rename, overwrite, or fail", nil},
		{"storage ok", `{"storage":{"defaultDownloadDirectory":"x","temporaryDirectory":"y","minimumFreeSpaceBytes":0,"defaultConflictPolicy":" Overwrite "}}`, false, false, "", nil},
		{"manage qbit rejected", `{"torrent":{"manageQBitGlobalNetworkSettings":true}}`, false, false, "global qBittorrent network settings are unavailable", nil},
		{"bad qbit url", `{"qbittorrent":{"url":"http://u:p@h"}}`, false, false, "embedded user credentials", nil},
		{"empty qbit user", `{"qbittorrent":{"username":" "}}`, false, false, "username cannot be empty", nil},
		{"qbit password without store", `{"qbittorrent":{"password":"p"}}`, true, false, "", securestore.ErrUnavailable},
		{"qbit clear without usable store", `{"qbittorrent":{"clearPassword":true}}`, false, true, "", securestore.ErrUnavailable},
		{"qbit ok", `{"qbittorrent":{"url":"http://127.0.0.1:1","username":"a","password":"p"}}`, false, false, "", nil},
		{"proxy password without store", `{"network":{"proxyPassword":"x"}}`, true, false, "", securestore.ErrUnavailable},
		{"sensitive header without store", `{"network":{"httpHeaders":[{"name":"Authorization","value":"x"}]}}`, true, false, "", securestore.ErrUnavailable},
		{"invalid header name", `{"network":{"httpHeaders":[{"name":"Host","value":"x"}]}}`, false, false, "transport-owned", nil},
		{"network all fields ok", `{"network":{"globalDownloadLimitBytesPerSecond":1,
			"proxy":{"mode":"system"},"userAgent":" ua ","httpHeaders":[{"name":"X-A","value":"1"}],
			"retryPolicy":{"maxAttempts":1},"timeoutPolicy":{"connectTimeoutSeconds":1},
			"directConnections":{"split":2,"maxConnectionsPerServer":2,"minSplitSizeBytes":1048576}}}`, false, false, "", nil},
		{"invalid direct connections", `{"network":{"directConnections":{"split":0,"maxConnectionsPerServer":1,"minSplitSizeBytes":1048576}}}`, false, false, "between 1 and 16", nil},
		{"torrent download negative", `{"torrent":{"downloadLimitBytesPerSecond":-1}}`, false, false, "bandwidth limit", nil},
		{"torrent upload negative", `{"torrent":{"uploadLimitBytesPerSecond":-1}}`, false, false, "bandwidth limit", nil},
		{"torrent invalid seeding", `{"torrent":{"seedingPolicy":{"mode":"ratio"}}}`, false, false, "ratio seeding requires", nil},
		{"torrent ok", `{"torrent":{"downloadLimitBytesPerSecond":1,"uploadLimitBytesPerSecond":2,
			"seedingPolicy":{"mode":"unlimited"},"manageQBitGlobalNetworkSettings":false}}`, false, false, "", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newCovEnv(t, !c.noStore)
			if c.unavailable {
				e.useUnavailableStore()
			}
			err := e.svc.ValidateUpdate(ctx, jsonReq(t, c.body))
			switch {
			case c.wantErr != nil:
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want %v", err, c.wantErr)
				}
			case c.want != "":
				mustErrContain(t, err, c.want)
			default:
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
			}
			if len(e.repo.vals) != 0 {
				t.Errorf("ValidateUpdate persisted values: %v", e.repo.vals)
			}
		})
	}

	t.Run("nil request", func(t *testing.T) {
		e := newCovEnv(t, false)
		if err := e.svc.ValidateUpdate(ctx, nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("GetSettings failure propagates", func(t *testing.T) {
		e := newCovEnv(t, true)
		e.secrets.fail("has", SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass, errBoom)
		if err := e.svc.ValidateUpdate(ctx, jsonReq(t, `{"network":{}}`)); !errors.Is(err, errBoom) {
			t.Fatalf("err = %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// ResolveJobPolicy / runtime policies
// ---------------------------------------------------------------------------

func TestCov_ResolveJobPolicyDefaultsByType(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, true)
	if _, err := e.svc.UpdatePowerSettings(ctx, jsonReq(t, `{
		"network":{"globalDownloadLimitBytesPerSecond":100,"userAgent":"UA",
			"proxy":{"mode":"custom","protocol":"http","host":"p.local","port":8080},
			"httpHeaders":[{"name":"X-Plain","value":"pv"},{"name":"X-Api-Key","value":"secret-key"}]},
		"torrent":{"downloadLimitBytesPerSecond":7,"uploadLimitBytesPerSecond":8}}`)); err != nil {
		t.Fatal(err)
	}

	p, rt, err := e.svc.ResolveJobPolicy(ctx, "t1", "torrent", nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.DownloadLimitBytesPerSecond != 7 || p.UploadLimitBytesPerSecond != 8 || p.Proxy.Mode != networkpolicy.ProxyModeDisabled || p.DirectConnections != nil {
		t.Errorf("torrent policy = %+v", p)
	}

	p, rt, err = e.svc.ResolveJobPolicy(ctx, "d1", "download", nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.DownloadLimitBytesPerSecond != 0 || p.DirectConnections == nil || p.DirectConnections.Split != 5 || p.Proxy.Host != "p.local" {
		t.Errorf("download policy = %+v", p)
	}
	if rt.HeaderValues["x-plain"] != "pv" || rt.HeaderValues["x-api-key"] != "secret-key" {
		t.Errorf("runtime headers = %v", rt.HeaderValues)
	}
	for _, h := range p.HTTPHeaders {
		if h.Sensitive && (h.Value != "" || !h.HasValue) {
			t.Errorf("sensitive header leaked or lost: %+v", h)
		}
	}
	// The inherited sensitive header value is copied into the job's own scope.
	if v, _ := e.store.Get(ctx, "job", "d1", "header:x-api-key"); v != "secret-key" {
		t.Errorf("job-scoped header = %q", v)
	}
	if rt.Policy.UserAgent != "UA" {
		t.Errorf("runtime policy not populated: %+v", rt.Policy)
	}

	// RuntimePolicyForJob reconstructs the same header values from the job scope.
	rt2, err := e.svc.RuntimePolicyForJob(ctx, "d1", p)
	if err != nil {
		t.Fatal(err)
	}
	if rt2.HeaderValues["x-api-key"] != "secret-key" || rt2.HeaderValues["x-plain"] != "pv" {
		t.Errorf("RuntimePolicyForJob headers = %v", rt2.HeaderValues)
	}

	p, _, err = e.svc.ResolveJobPolicy(ctx, "m1", "media", nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.DirectConnections != nil || p.Proxy.Host != "p.local" {
		t.Errorf("media policy = %+v", p)
	}
}

func TestCov_ResolveJobPolicyOverrides(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, true)
	ov := &networkpolicy.JobNetworkPolicyOverride{
		DownloadLimitBytesPerSecond: ptr(int64(11)),
		Proxy:                       &networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolHTTP, Host: "o.local", Port: 1},
		ProxyPassword:               ptr("opw"),
		UserAgent:                   ptr("OUA"),
		HTTPHeaders:                 &[]networkpolicy.HTTPHeader{{Name: "Cookie", Value: "c=1"}, {Name: "Authorization", ClearValue: true}},
		RetryPolicy:                 &networkpolicy.RetryPolicy{MaxAttempts: 2},
		TimeoutPolicy:               &networkpolicy.TimeoutPolicy{ConnectTimeoutSeconds: 3},
		DirectConnections:           &networkpolicy.DirectConnectionPolicy{Split: 2, MaxConnectionsPerServer: 2, MinSplitSizeBytes: 1 << 20},
	}
	e.secrets.data[k3("job", "j1", "header:authorization")] = []byte("stale")
	p, rt, err := e.svc.ResolveJobPolicy(ctx, "j1", "download", ov)
	if err != nil {
		t.Fatal(err)
	}
	if p.DownloadLimitBytesPerSecond != 11 || p.UserAgent != "OUA" || p.RetryPolicy.MaxAttempts != 2 ||
		p.TimeoutPolicy.ConnectTimeoutSeconds != 3 || p.DirectConnections.Split != 2 ||
		!p.Proxy.HasPassword || p.Proxy.SecretSource != "encrypted" {
		t.Errorf("policy = %+v", p)
	}
	if rt.ProxyPassword != "opw" || rt.HeaderValues["cookie"] != "c=1" {
		t.Errorf("runtime = %+v", rt)
	}
	if _, ok := e.secrets.data[k3("job", "j1", "header:authorization")]; ok {
		t.Error("cleared header secret not deleted")
	}
	if v, _ := e.store.Get(ctx, "job", "j1", "proxy_password"); v != "opw" {
		t.Errorf("job proxy password = %q", v)
	}

	// RuntimePolicyForJob reads the persisted job-scoped password back.
	rt2, err := e.svc.RuntimePolicyForJob(ctx, "j1", p)
	if err != nil || rt2.ProxyPassword != "opw" || rt2.HeaderValues["cookie"] != "c=1" {
		t.Fatalf("RuntimePolicyForJob = %+v, %v", rt2, err)
	}

	// Torrent upload override + clearing job proxy password.
	p, rt, err = e.svc.ResolveJobPolicy(ctx, "j1", "torrent", &networkpolicy.JobNetworkPolicyOverride{
		UploadLimitBytesPerSecond: ptr(int64(5)), ClearProxyPassword: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.UploadLimitBytesPerSecond != 5 || p.Proxy.HasPassword || rt.ProxyPassword != "" {
		t.Errorf("torrent clear: %+v %+v", p, rt)
	}
	if _, ok := e.secrets.data[k3("job", "j1", "proxy_password")]; ok {
		t.Error("job proxy password not deleted")
	}
}

func TestCov_ResolveJobPolicyErrors(t *testing.T) {
	ctx := context.Background()
	httpsProxy := &networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolSOCKS5, Host: "h", Port: 1}
	cases := []struct {
		name    string
		jobType string
		ov      *networkpolicy.JobNetworkPolicyOverride
		setup   func(e *covEnv)
		want    string
		wantErr error
	}{
		{"GetSettings fails", "media", nil, func(e *covEnv) {
			e.secrets.fail("has", SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass, errBoom)
		}, "", errBoom},
		{"invalid policy", "media", &networkpolicy.JobNetworkPolicyOverride{DownloadLimitBytesPerSecond: ptr(int64(-1))}, nil, "bandwidth limit", nil},
		{"torrent rejects UA", "torrent", &networkpolicy.JobNetworkPolicyOverride{UserAgent: ptr("x")}, nil, "not supported for torrent jobs", nil},
		{"non-torrent upload", "media", &networkpolicy.JobNetworkPolicyOverride{UploadLimitBytesPerSecond: ptr(int64(1))}, nil, "upload limits are supported only for torrent", nil},
		{"media split", "media", &networkpolicy.JobNetworkPolicyOverride{DirectConnections: &networkpolicy.DirectConnectionPolicy{Split: 1, MaxConnectionsPerServer: 1, MinSplitSizeBytes: 1 << 20}}, nil, "unsupported for media jobs", nil},
		{"download socks proxy", "download", &networkpolicy.JobNetworkPolicyOverride{Proxy: httpsProxy}, nil, "only custom HTTP proxies", nil},
		{"global proxy password read fails", "media", nil, func(e *covEnv) {
			e.secrets.data[k3("settings", "global", "proxy_password")] = []byte("x")
			e.secrets.fail("get", "settings", "global", "proxy_password", errBoom)
		}, "", errBoom},
		{"override password without usable store", "media", &networkpolicy.JobNetworkPolicyOverride{ProxyPassword: ptr("p")},
			func(e *covEnv) { e.useUnavailableStore() }, "", securestore.ErrUnavailable},
		{"override password put fails", "media", &networkpolicy.JobNetworkPolicyOverride{ProxyPassword: ptr("p")},
			func(e *covEnv) { e.secrets.fail("set", "job", "j", "proxy_password", errBoom) }, "", errBoom},
		{"clear password delete fails", "media", &networkpolicy.JobNetworkPolicyOverride{ClearProxyPassword: true},
			func(e *covEnv) { e.secrets.fail("del", "job", "j", "proxy_password", errBoom) }, "", errBoom},
		{"clear header delete fails", "media", &networkpolicy.JobNetworkPolicyOverride{HTTPHeaders: &[]networkpolicy.HTTPHeader{{Name: "Cookie", ClearValue: true}}},
			func(e *covEnv) { e.secrets.fail("del", "job", "j", "header:cookie", errBoom) }, "", errBoom},
		{"sensitive header without usable store", "media", &networkpolicy.JobNetworkPolicyOverride{HTTPHeaders: &[]networkpolicy.HTTPHeader{{Name: "Cookie", Value: "v"}}},
			func(e *covEnv) { e.useUnavailableStore() }, "", securestore.ErrUnavailable},
		{"sensitive header put fails", "media", &networkpolicy.JobNetworkPolicyOverride{HTTPHeaders: &[]networkpolicy.HTTPHeader{{Name: "Cookie", Value: "v"}}},
			func(e *covEnv) { e.secrets.fail("set", "job", "j", "header:cookie", errBoom) }, "", errBoom},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newCovEnv(t, true)
			if c.setup != nil {
				c.setup(e)
			}
			_, rt, err := e.svc.ResolveJobPolicy(ctx, "j", c.jobType, c.ov)
			if rt != nil {
				t.Errorf("runtime returned alongside error: %+v", rt)
			}
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want %v", err, c.wantErr)
				}
				return
			}
			mustErrContain(t, err, c.want)
		})
	}
}

func TestCov_ResolveJobPolicyEnvironmentProxyPassword(t *testing.T) {
	e := newCovEnv(t, false)
	t.Setenv("DEFAULT_PROXY_MODE", "custom")
	t.Setenv("DEFAULT_PROXY_PROTOCOL", "http")
	t.Setenv("DEFAULT_PROXY_HOST", "envproxy")
	t.Setenv("DEFAULT_PROXY_PORT", "8080")
	t.Setenv("DEFAULT_PROXY_PASSWORD", "envpw")
	p, rt, err := e.svc.ResolveJobPolicy(context.Background(), "j", "download", &networkpolicy.JobNetworkPolicyOverride{ClearProxyPassword: false,
		HTTPHeaders: &[]networkpolicy.HTTPHeader{{Name: "Cookie", ClearValue: true}, {Name: "Authorization"}}})
	if err != nil {
		t.Fatal(err)
	}
	if rt.ProxyPassword != "envpw" || p.Proxy.SecretSource != "environment" {
		t.Errorf("runtime = %+v policy = %+v", rt, p.Proxy)
	}

	rt2, err := e.svc.RuntimePolicyForJob(context.Background(), "j", networkpolicy.JobNetworkPolicy{Proxy: p.Proxy})
	if err != nil || rt2.ProxyPassword != "envpw" {
		t.Fatalf("RuntimePolicyForJob = %+v %v", rt2, err)
	}
	g, err := e.svc.RuntimeGlobalNetworkPolicy(context.Background())
	if err != nil || g.ProxyPassword != "envpw" || g.Policy.Proxy.Host != "envproxy" {
		t.Fatalf("RuntimeGlobalNetworkPolicy = %+v %v", g, err)
	}
}

func TestCov_RuntimePolicyForJobErrors(t *testing.T) {
	ctx := context.Background()
	sensitive := networkpolicy.JobNetworkPolicy{HTTPHeaders: []networkpolicy.HTTPHeader{{Name: "Cookie", Sensitive: true}}}

	e := newCovEnv(t, false)
	if _, err := e.svc.RuntimePolicyForJob(ctx, "j", sensitive); !errors.Is(err, securestore.ErrUnavailable) {
		t.Errorf("no store err = %v", err)
	}
	// Without a store, an encrypted proxy password simply cannot be loaded.
	rt, err := e.svc.RuntimePolicyForJob(ctx, "j", networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{HasPassword: true, SecretSource: "encrypted"}})
	if err != nil || rt.ProxyPassword != "" {
		t.Errorf("no store proxy = %+v %v", rt, err)
	}

	e = newCovEnv(t, true)
	e.secrets.data[k3("job", "j", "header:cookie")] = []byte("x")
	e.secrets.fail("get", "job", "j", "header:cookie", errBoom)
	if _, err := e.svc.RuntimePolicyForJob(ctx, "j", sensitive); !errors.Is(err, errBoom) {
		t.Errorf("header get err = %v", err)
	}
	e.secrets.data[k3("job", "j", "proxy_password")] = []byte("x")
	e.secrets.fail("get", "job", "j", "proxy_password", errBoom)
	if _, err := e.svc.RuntimePolicyForJob(ctx, "j", networkpolicy.JobNetworkPolicy{Proxy: networkpolicy.ProxyPolicy{HasPassword: true}}); !errors.Is(err, errBoom) {
		t.Errorf("proxy get err = %v", err)
	}
}

func TestCov_RuntimeGlobalNetworkPolicy(t *testing.T) {
	ctx := context.Background()

	e := newCovEnv(t, true)
	e.secrets.fail("has", SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass, errBoom)
	if _, err := e.svc.RuntimeGlobalNetworkPolicy(ctx); !errors.Is(err, errBoom) {
		t.Errorf("GetSettings err = %v", err)
	}

	e = newCovEnv(t, true)
	if _, err := e.svc.UpdatePowerSettings(ctx, jsonReq(t, `{"network":{"proxyPassword":"gpw",
		"proxy":{"mode":"custom","protocol":"http","host":"g","port":1}}}`)); err != nil {
		t.Fatal(err)
	}
	rt, err := e.svc.RuntimeGlobalNetworkPolicy(ctx)
	if err != nil || rt.ProxyPassword != "gpw" || rt.Policy.Proxy.Host != "g" {
		t.Fatalf("rt = %+v %v", rt, err)
	}
	e.secrets.fail("get", "settings", "global", "proxy_password", errBoom)
	if _, err := e.svc.RuntimeGlobalNetworkPolicy(ctx); !errors.Is(err, errBoom) {
		t.Errorf("get err = %v", err)
	}

	e = newCovEnv(t, false)
	rt, err = e.svc.RuntimeGlobalNetworkPolicy(ctx)
	if err != nil || rt.ProxyPassword != "" || rt.Policy.Proxy.Mode != networkpolicy.ProxyModeDisabled {
		t.Fatalf("defaults rt = %+v %v", rt, err)
	}
}

// ---------------------------------------------------------------------------
// queue / storage / tray
// ---------------------------------------------------------------------------

func TestCov_QueueSettings(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, true)
	if got := e.svc.EffectiveMaxConcurrentDownloads(ctx); got != DefaultMaxConcurrent {
		t.Errorf("default effective = %d", got)
	}
	e.secrets.fail("has", SecretScopeSettings, SecretOwnerGlobal, SecretFieldQBitPass, errBoom)
	e.repo.vals[KeyMaxConcurrentDownloads] = "9"
	if got := e.svc.EffectiveMaxConcurrentDownloads(ctx); got != DefaultMaxConcurrent {
		t.Errorf("effective on error = %d, want default", got)
	}

	e = newCovEnv(t, false)
	e.repo.setErr[KeyMaxConcurrentDownloads] = errBoom
	if _, err := e.svc.UpdateQueueSettings(ctx, 4); !errors.Is(err, errBoom) {
		t.Errorf("set err = %v", err)
	}
}

func TestCov_UpdateStorageSettings(t *testing.T) {
	ctx := context.Background()

	t.Run("nil request returns current", func(t *testing.T) {
		e := newCovEnv(t, false)
		for _, r := range []*UpdateSettingsRequest{nil, {}} {
			st, err := e.svc.UpdateStorageSettings(ctx, r)
			if err != nil || st.Storage.DefaultConflictPolicy != DefaultConflictPolicy {
				t.Fatalf("got %+v %v", st, err)
			}
		}
	})

	t.Run("persists all fields", func(t *testing.T) {
		e := newCovEnv(t, false)
		dl := filepath.Join(e.dir, "new", "dl")
		tmp := filepath.Join(e.dir, "new", "tmp")
		body, _ := json.Marshal(map[string]any{"storage": map[string]any{
			"defaultDownloadDirectory": "  " + dl + "  ", "temporaryDirectory": tmp,
			"minimumFreeSpaceBytes": 123, "defaultConflictPolicy": " FAIL ",
		}})
		st, err := e.svc.UpdateStorageSettings(ctx, jsonReq(t, string(body)))
		if err != nil {
			t.Fatal(err)
		}
		if st.Storage.DefaultDownloadDirectory != dl || st.Storage.TemporaryDirectory != tmp ||
			st.Storage.MinimumFreeSpaceBytes != 123 || st.Storage.DefaultConflictPolicy != "fail" {
			t.Errorf("storage = %+v", st.Storage)
		}
		for _, d := range []string{dl, tmp} {
			if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
				t.Errorf("%s not created: %v", d, err)
			}
		}
	})

	t.Run("errors", func(t *testing.T) {
		e := newCovEnv(t, false)
		blocker := filepath.Join(e.dir, "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		under := filepath.Join(blocker, "sub")
		ok := filepath.Join(e.dir, "ok")
		cases := []struct {
			name   string
			body   map[string]any
			setErr string
			want   string
		}{
			{"empty download dir", map[string]any{"defaultDownloadDirectory": " "}, "", "defaultDownloadDirectory cannot be empty"},
			{"download dir uncreatable", map[string]any{"defaultDownloadDirectory": under}, "", "cannot create or access defaultDownloadDirectory"},
			{"download dir persist", map[string]any{"defaultDownloadDirectory": ok}, KeyDefaultDownloadDirectory, "persist defaultDownloadDirectory"},
			{"empty temp dir", map[string]any{"temporaryDirectory": ""}, "", "temporaryDirectory cannot be empty"},
			{"temp dir uncreatable", map[string]any{"temporaryDirectory": under}, "", "cannot create or access temporaryDirectory"},
			{"temp dir persist", map[string]any{"temporaryDirectory": ok}, KeyTemporaryDirectory, "persist temporaryDirectory"},
			{"negative free space", map[string]any{"minimumFreeSpaceBytes": -1}, "", "cannot be negative"},
			{"free space persist", map[string]any{"minimumFreeSpaceBytes": 1}, KeyMinimumFreeSpaceBytes, "persist minimumFreeSpaceBytes"},
			{"bad policy", map[string]any{"defaultConflictPolicy": "keep"}, "", "must be rename, overwrite, or fail"},
			{"policy persist", map[string]any{"defaultConflictPolicy": "rename"}, KeyDefaultConflictPolicy, "persist defaultConflictPolicy"},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				e.repo.setErr = map[string]error{}
				if c.setErr != "" {
					e.repo.setErr[c.setErr] = errBoom
				}
				body, _ := json.Marshal(map[string]any{"storage": c.body})
				_, err := e.svc.UpdateStorageSettings(ctx, jsonReq(t, string(body)))
				mustErrContain(t, err, c.want)
			})
		}
	})
}

func TestCov_CloseToTray(t *testing.T) {
	ctx := context.Background()
	e := newCovEnv(t, false)
	e.repo.getErr[KeyCloseToTray] = errBoom
	if v, err := e.svc.GetCloseToTray(ctx); err != nil || v != DefaultCloseToTray {
		t.Errorf("get error -> %v %v", v, err)
	}
	delete(e.repo.getErr, KeyCloseToTray)
	e.repo.vals[KeyCloseToTray] = "not-a-bool"
	if v, err := e.svc.GetCloseToTray(ctx); err != nil || v != DefaultCloseToTray {
		t.Errorf("unparseable -> %v %v", v, err)
	}
	if err := e.svc.SetCloseToTray(ctx, false); err != nil {
		t.Fatal(err)
	}
	if v, _ := e.svc.GetCloseToTray(ctx); v {
		t.Error("SetCloseToTray(false) not persisted")
	}
}
