package settings

import (
	"maps"
	"net/url"
	"testing"
)

// When the new link of a download leads to another server, that server gets the headers of Settings, like every server, but
// not the secret ones that were entered for the old link.
func TestHeadersWithANewLink(t *testing.T) {
	const ownHeaders = `{"httpHeaders":[{"name":"X-Api-Key","value":"of-the-job"},{"name":"X-Plain","value":"plain"}]}`
	for _, tc := range []struct {
		name, override, to string
		want               map[string]string
	}{
		{"of Settings", `{}`, "https://mirror.example/a.zip", map[string]string{"x-api-key": "of-settings"}},
		{"of the job", ownHeaders, "https://mirror.example/a.zip", map[string]string{"x-plain": "plain"}},
		{"of the job, same server", ownHeaders, "https://files.example/b.zip", map[string]string{"x-api-key": "of-the-job", "x-plain": "plain"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCovEnv(t, true)
			e.save(t, `{"network":{"httpHeaders":[{"name":"X-Api-Key","value":"of-settings"}]}}`)
			p := e.resolve(t, "j", "download", tc.override)

			from, err := url.Parse("https://files.example/a.zip")
			if err != nil {
				t.Fatal(err)
			}
			to, err := url.Parse(tc.to)
			if err != nil {
				t.Fatal(err)
			}
			if p, err = e.svc.PolicyForNewLink(t.Context(), "j", p, from, to); err != nil {
				t.Fatal(err)
			}
			if got := e.runtime(t, "j", p).HeaderValues; !maps.Equal(got, tc.want) {
				t.Errorf("the headers are %v, want %v", got, tc.want)
			}
		})
	}
}
