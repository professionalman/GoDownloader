package job_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

// policyRecorder is a torrent engine that only notes the network settings a torrent is added with.
type policyRecorder struct {
	job.ITorrentEngine
	policy *networkpolicy.RuntimePolicy
	added  chan *networkpolicy.RuntimePolicy
}

func (e *policyRecorder) Capabilities() networkpolicy.EngineCapabilities {
	return networkpolicy.EngineCapabilities{Proxy: true, PerJobDownloadLimit: true,
		ProxyProtocols: []networkpolicy.ProxyProtocol{networkpolicy.ProxyProtocolHTTP, networkpolicy.ProxyProtocolSOCKS5}}
}
func (e *policyRecorder) GetTorrentOwnership(context.Context, string) (*job.TorrentOwnership, error) {
	return nil, nil
}
func (e *policyRecorder) SetTorrentPolicy(_ context.Context, _ string, policy *networkpolicy.RuntimePolicy) error {
	e.policy = policy
	return nil
}
func (e *policyRecorder) AddMagnet(context.Context, string, string, string) (string, error) {
	e.added <- e.policy
	return "", errors.New("enough for this test")
}

// The proxy of the Settings, or the one chosen for the torrent, reaches the built-in torrent engine with its password.
func TestTorrentsUseTheProxyOfTheSettings(t *testing.T) {
	ctx := context.Background()
	e := newNetworkEnv(t, true)
	eng := &policyRecorder{added: make(chan *networkpolicy.RuntimePolicy, 1)}
	e.registry.Register("torrent", eng)
	magnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"
	add := func(override *networkpolicy.JobNetworkPolicyOverride) *networkpolicy.RuntimePolicy {
		t.Helper()
		j, err := e.manager.CreateWithOptions(ctx, magnet, job.CreateOptions{NetworkPolicy: override})
		if err != nil || j.Engine != "torrent" {
			t.Fatalf("%+v (%v)", j, err)
		}
		select {
		case policy := <-eng.added:
			return policy
		case <-time.After(30 * time.Second):
			t.Fatal("the torrent was not added")
			return nil
		}
	}

	e.save(t, `{"network":{"proxy":{"mode":"custom","protocol":"socks5","host":"global","port":1080},"proxyPassword":"pw","globalDownloadLimitBytesPerSecond":2048}}`)
	if p := add(nil); p.Policy.Proxy.Host != "global" || p.ProxyPassword != "pw" || p.Policy.DownloadLimitBytesPerSecond != 2048 {
		t.Fatalf("%+v", p)
	}
	own := networkpolicy.ProxyPolicy{Mode: networkpolicy.ProxyModeCustom, Protocol: networkpolicy.ProxyProtocolHTTP, Host: "own", Port: 8080}
	if p := add(&networkpolicy.JobNetworkPolicyOverride{Proxy: &own}); p.Policy.Proxy.Host != "own" || p.ProxyPassword != "" {
		t.Fatalf("%+v", p)
	}

	e.save(t, `{"network":{"proxy":{"mode":"custom","protocol":"https","host":"global","port":1080}}}`)
	_, err := e.manager.CreateWithOptions(ctx, magnet, job.CreateOptions{})
	var appErr *job.AppError
	if !errors.As(err, &appErr) || appErr.Code != job.ErrInvalidProxyConfiguration {
		t.Fatalf("a torrent cannot use an HTTPS proxy: %v", err)
	}
}
