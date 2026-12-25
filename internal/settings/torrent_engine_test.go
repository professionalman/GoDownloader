package settings

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"downloader/internal/networkpolicy"
)

func updateSettings(t *testing.T, e *covEnv, body string) error {
	t.Helper()
	var req UpdateSettingsRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.ValidateUpdate(context.Background(), &req); err != nil {
		return err
	}
	_, err := e.svc.UpdatePowerSettings(context.Background(), &req)
	return err
}

func TestTorrentEngineSettingPersistsAndValidates(t *testing.T) {
	e := newCovEnv(t, false)
	ctx := context.Background()
	e.svc.SetAutomaticTorrentEngine(func() string { return "torrent" })
	expect := func(want string) {
		t.Helper()
		st, err := e.svc.GetSettings(ctx)
		if err != nil || st.Network.TorrentEngine != want || st.TorrentEngineAutomatic != "torrent" {
			t.Fatalf("want %q: %+v (%v)", want, st, err)
		}
	}
	expect("")
	for _, choice := range []string{"torrent", "qbittorrent"} {
		if err := updateSettings(t, e, `{"network":{"torrentEngine":"`+choice+`"}}`); err != nil {
			t.Fatal(err)
		}
		expect(choice)
	}
	// Other network edits keep the choice.
	if err := updateSettings(t, e, `{"network":{"userAgent":"UA"}}`); err != nil {
		t.Fatal(err)
	}
	expect("qbittorrent")
	if err := updateSettings(t, e, `{"network":{"torrentEngine":"aria2"}}`); err == nil {
		t.Fatal("invalid engine accepted by ValidateUpdate")
	}
	var bad UpdateSettingsRequest
	_ = json.Unmarshal([]byte(`{"network":{"torrentEngine":"aria2"}}`), &bad)
	if _, err := e.svc.UpdatePowerSettings(ctx, &bad); err == nil {
		t.Fatal("invalid engine accepted by UpdatePowerSettings")
	}
	if err := updateSettings(t, e, `{"network":{"torrentEngine":""}}`); err != nil {
		t.Fatal(err)
	}
	expect("")
}

func TestUsesQBittorrent(t *testing.T) {
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); strings.HasPrefix(strings.ToUpper(name), "QBIT_") {
			t.Setenv(name, "")
		}
	}
	ctx := context.Background()
	for body, want := range map[string]bool{
		`{}`:                             false,
		`{"network":{"userAgent":"UA"}}`: false,
		`{"qbittorrent":{"url":"http://127.0.0.1:8081","username":"admin"}}`: false, // stored by older versions
		`{"qbittorrent":{"url":"http://127.0.0.1:8080"}}`:                    true,
		`{"qbittorrent":{"username":"me"}}`:                                  true,
		`{"qbittorrent":{"password":"secret"}}`:                              true,
		`{"network":{"torrentEngine":"torrent"},"queue":null}`:               false,
	} {
		e := newCovEnv(t, true)
		if err := updateSettings(t, e, body); err != nil {
			t.Fatal(err)
		}
		if got := e.svc.UsesQBittorrent(ctx); got != want {
			t.Errorf("%s: %v, want %v", body, got, want)
		}
	}
	for _, name := range []string{"QBIT_URL", "QBIT_USERNAME", "QBIT_PASSWORD", "QBIT_TIMEOUT"} {
		t.Run(name, func(t *testing.T) {
			e := newCovEnv(t, false)
			t.Setenv(name, "x")
			if !e.svc.UsesQBittorrent(ctx) {
				t.Fatal("set in the environment, but not seen")
			}
		})
	}
}

// The built-in torrent engine uses the proxy of the job. With qBittorrent it would only look as if it did.
func TestTorrentPolicyWithProxy(t *testing.T) {
	e := newCovEnv(t, true)
	ctx := context.Background()
	if err := updateSettings(t, e, `{"network":{"proxy":{"mode":"custom","protocol":"socks5","host":"global","port":1080},"proxyPassword":"pw"}}`); err != nil {
		t.Fatal(err)
	}
	p, rt, err := e.svc.ResolveJobPolicyWithProxy(ctx, "a", "torrent", nil)
	if err != nil || p.Proxy.Host != "global" || !p.Inherits(networkpolicy.PartProxy) || p.Inherits(networkpolicy.PartUserAgent) || rt.ProxyPassword != "pw" {
		t.Fatalf("%+v %+v (%v)", p, rt, err)
	}
	own := &networkpolicy.JobNetworkPolicyOverride{Proxy: &networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolHTTP, Host: "own", Port: 8080}}
	p, rt, err = e.svc.ResolveJobPolicyWithProxy(ctx, "b", "torrent", own)
	if err != nil || rt.Policy.Proxy.Host != "own" || p.Inherits(networkpolicy.PartProxy) || rt.ProxyPassword != "" {
		t.Fatalf("%+v %+v (%v)", p, rt, err)
	}
	if _, _, err := e.svc.ResolveJobPolicy(ctx, "c", "torrent", own); err == nil {
		t.Fatal("qBittorrent cannot use the proxy of a job")
	}
	agent := "UA"
	if _, _, err := e.svc.ResolveJobPolicyWithProxy(ctx, "d", "torrent", &networkpolicy.JobNetworkPolicyOverride{UserAgent: &agent}); err == nil {
		t.Fatal("no torrent engine uses a user agent")
	}
	// The stored proxy is not a copy: a changed one counts from the next start of the torrent.
	if err := updateSettings(t, e, `{"network":{"proxy":{"mode":"disabled"}}}`); err != nil {
		t.Fatal(err)
	}
	p, _, _ = e.svc.ResolveJobPolicyWithProxy(ctx, "e", "torrent", nil)
	if rt, err := e.svc.RuntimePolicyForJob(ctx, "e", p); err != nil || rt.Policy.Proxy.Mode != networkpolicy.ProxyModeDisabled {
		t.Fatalf("%+v (%v)", rt, err)
	}
}

// Without the settings nobody knows whether there is a proxy, so no download may start with the defaults.
func TestUnreadableNetworkSettingsAreAnError(t *testing.T) {
	e := newCovEnv(t, false)
	ctx := context.Background()
	p, _, err := e.svc.ResolveJobPolicyWithProxy(ctx, "a", "torrent", nil)
	if err != nil {
		t.Fatal(err)
	}
	e.repo.getErr[KeyV07PowerSettings] = errors.New("database is locked")
	if rt, err := e.svc.RuntimePolicyForJob(ctx, "a", p); err == nil {
		t.Fatalf("got %+v", rt)
	}
}
