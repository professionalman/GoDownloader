package settings

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"downloader/internal/networkpolicy"
)

const (
	proxyWithPassword = `{"network":{"proxy":{"mode":"custom","protocol":"http","host":"proxy.local","port":8080,"username":"user"},"proxyPassword":"%s"}}`
	jobProxyPassword  = "typed-for-the-job"
)

func (e *covEnv) save(t *testing.T, raw string) {
	t.Helper()
	if _, err := e.svc.UpdatePowerSettings(context.Background(), jsonReq(t, raw)); err != nil {
		t.Fatal(err)
	}
}

func (e *covEnv) runtime(t *testing.T, id string, p networkpolicy.JobNetworkPolicy) *networkpolicy.RuntimePolicy {
	t.Helper()
	rt, err := e.svc.RuntimePolicyForJob(context.Background(), id, p)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

func (e *covEnv) resolve(t *testing.T, id, jobType, override string) networkpolicy.JobNetworkPolicy {
	t.Helper()
	ov := &networkpolicy.JobNetworkPolicyOverride{}
	if err := json.Unmarshal([]byte(override), ov); err != nil {
		t.Fatal(err)
	}
	p, _, err := e.svc.ResolveJobPolicy(context.Background(), id, jobType, ov)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A queued job starts with the Settings of that moment, except for what the user chose for the job itself.
func TestQueuedJobStartsWithCurrentSettings(t *testing.T) {
	for _, jobType := range []string{"download", "media"} {
		t.Run(jobType, func(t *testing.T) {
			e := newCovEnv(t, true)
			e.save(t, strings.Replace(proxyWithPassword, "%s", "old-password", 1))
			p := e.resolve(t, "j", jobType, `{"userAgent":"Chosen"}`)
			if stored, _ := json.Marshal(p); strings.Contains(string(stored), "old-password") {
				t.Fatalf("the stored policy contains the password: %s", stored)
			}

			e.save(t, `{"network":{"proxy":{"mode":"custom","protocol":"http","host":"other.local","port":9090,"username":"new"},"proxyPassword":"new-password",
				"userAgent":"Settings","httpHeaders":[{"name":"X-Api-Key","value":"new-key"}],"retryPolicy":{"maxAttempts":7},"timeoutPolicy":{"connectTimeoutSeconds":8}}}`)
			rt := e.runtime(t, "j", p)
			if rt.Policy.Proxy.Host != "other.local" || rt.ProxyPassword != "new-password" || rt.HeaderValues["x-api-key"] != "new-key" ||
				rt.Policy.RetryPolicy.MaxAttempts != 7 || rt.Policy.TimeoutPolicy.ConnectTimeoutSeconds != 8 {
				t.Errorf("not the current settings: %+v", rt)
			}
			if rt.Policy.UserAgent != "Chosen" {
				t.Errorf("the job's own user agent became %q", rt.Policy.UserAgent)
			}
		})
	}
}

func TestProxyChosenForAJob(t *testing.T) {
	const settingsProxy = `"mode":"custom","protocol":"http","host":"proxy.local","port":8080,"username":"user"`
	cases := map[string]struct {
		override     string
		wantPassword string
		inherited    bool
	}{
		"the proxy of Settings without its password": {`{"proxy":{` + settingsProxy + `}}`, "current", true},
		"the same with other exceptions":             {`{"proxy":{` + settingsProxy + `,"noProxy":["intranet"]}}`, "current", false},
		"the same with an own password":              {`{"proxy":{` + settingsProxy + `},"proxyPassword":"` + jobProxyPassword + `"}`, jobProxyPassword, false},
		"the same without any password":              {`{"proxy":{` + settingsProxy + `},"clearProxyPassword":true}`, "", false},
		"the same without any password, all parts chosen": {`{"proxy":{` + settingsProxy + `},"clearProxyPassword":true,"userAgent":"U","httpHeaders":[],
			"retryPolicy":{"maxAttempts":3},"timeoutPolicy":{},"directConnections":{"split":4,"maxConnectionsPerServer":4,"minSplitSizeBytes":20971520}}`, "", false},
		"another proxy that claims to have a password":      {`{"proxy":{"mode":"custom","protocol":"http","host":"foreign","port":8080,"username":"user","hasPassword":true}}`, "", false},
		"another proxy that points at the environment":      {`{"proxy":{"mode":"custom","protocol":"http","host":"foreign","port":1,"secretSource":"environment","hasPassword":true}}`, "", false},
		"another user name":                                 {`{"proxy":{"mode":"custom","protocol":"http","host":"proxy.local","port":8080,"username":"someone"}}`, "", false},
		"SOCKS5 with an own password":                       {`{"proxy":{"mode":"custom","protocol":"socks5","host":"s","port":1080,"username":"u"},"proxyPassword":"` + jobProxyPassword + `"}`, jobProxyPassword, false},
		"no proxy although Settings have one with password": {`{"proxy":{"mode":"disabled"}}`, "", false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newCovEnv(t, true)
			t.Setenv("DEFAULT_PROXY_PASSWORD", "from-the-environment")
			e.save(t, strings.Replace(proxyWithPassword, "%s", "old", 1))
			p := e.resolve(t, "j", "download", c.override)
			if p.Inherits(networkpolicy.PartProxy) != c.inherited {
				t.Errorf("inherited = %v", p.Inherited)
			}
			t.Setenv("DEFAULT_PROXY_PASSWORD", "")
			e.save(t, strings.Replace(proxyWithPassword, "%s", "current", 1))
			var stored networkpolicy.JobNetworkPolicy // as it is read from the database later
			if raw, err := json.Marshal(p); err != nil || json.Unmarshal(raw, &stored) != nil {
				t.Fatalf("policy cannot be stored: %v", err)
			}
			if got := e.runtime(t, "j", stored).ProxyPassword; got != c.wantPassword {
				t.Errorf("password = %q, want %q", got, c.wantPassword)
			}
		})
	}
}

// Jobs added by 0.9.2 say nothing about what they inherited: their values stay. That version forgot to keep the proxy
// password for them, so it comes from Settings when these still name the same proxy.
func TestJobFromAnOlderVersion(t *testing.T) {
	e := newCovEnv(t, true)
	e.save(t, strings.Replace(proxyWithPassword, "%s", "current", 1))
	var old networkpolicy.JobNetworkPolicy
	if err := json.Unmarshal([]byte(`{"downloadLimitBytesPerSecond":5,"userAgent":"Old","retryPolicy":{"maxAttempts":3},"timeoutPolicy":{},
		"proxy":{"mode":"custom","protocol":"http","host":"proxy.local","port":8080,"username":"user","hasPassword":true,"secretSource":"encrypted"}}`), &old); err != nil {
		t.Fatal(err)
	}
	rt := e.runtime(t, "j", old)
	if rt.ProxyPassword != "current" || !reflect.DeepEqual(rt.Policy, old) {
		t.Errorf("runtime = %+v", rt)
	}
	e.save(t, `{"network":{"proxy":{"mode":"custom","protocol":"http","host":"moved.local","port":8080,"username":"user"}}}`)
	rt = e.runtime(t, "j", old)
	if rt.ProxyPassword != "" || rt.Policy.Proxy.Host != "proxy.local" {
		t.Errorf("password of another proxy given away: %+v", rt)
	}
}
