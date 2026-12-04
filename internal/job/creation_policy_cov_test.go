package job

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"downloader/internal/networkpolicy"
	"downloader/internal/settings"
)

type stubTrackerEntries struct {
	entries []string
	err     error
}

func (s *stubTrackerEntries) EnabledEntries(context.Context) ([]string, error) {
	return s.entries, s.err
}

func settingsWith(t *testing.T, raw string) *settings.SettingsService {
	t.Helper()
	svc := settings.NewSettingsService(&applicationResultSettingsRepository{values: map[string]string{}}, t.TempDir(), t.TempDir())
	var req settings.UpdateSettingsRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdatePowerSettings(context.Background(), &req); err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestCov_AttachCreationPolicy(t *testing.T) {
	ctx := context.Background()
	m, _, _, cleanup, _ := setupManagerTest(t)
	defer cleanup()

	// Without settings: defaults, direct downloads get connection splitting.
	d := &Job{ID: "d", Type: TypeDownload}
	if err := m.attachCreationPolicy(ctx, d, CreateOptions{}); err != nil || d.NetworkPolicy.DirectConnections == nil || d.NetworkPolicy.DirectConnections.Split != 5 {
		t.Fatalf("download defaults: %+v %v", d.NetworkPolicy, err)
	}
	tj := &Job{ID: "t", Type: TypeTorrent}
	if err := m.attachCreationPolicy(ctx, tj, CreateOptions{Trackers: []string{"udp://a.example:1"}}); err != nil ||
		tj.SeedingPolicy.Mode != networkpolicy.SeedingModeNone || tj.SeedAfterComplete || len(tj.CustomTrackers) != 1 {
		t.Fatalf("torrent defaults: %+v %v", tj, err)
	}
	err := m.attachCreationPolicy(ctx, &Job{Type: TypeTorrent}, CreateOptions{SeedingPolicy: &networkpolicy.SeedingPolicy{Mode: "weird"}})
	requireAppCode(t, err, ErrInvalidSeedingPolicy)
	err = m.attachCreationPolicy(ctx, &Job{Type: TypeTorrent}, CreateOptions{Trackers: []string{"gopher://x"}})
	requireAppCode(t, err, ErrInvalidTrackerURL)

	// With settings: default seeding from settings and subscribed trackers appended.
	m.SetSettingsService(settingsWith(t, `{"torrent":{"seedingPolicy":{"mode":"unlimited"},"applyTrackerSubscriptionsToNewTorrents":true}}`))
	m.SetTrackerEntryProvider(&stubTrackerEntries{entries: []string{"https://sub.example/announce"}})
	tj = &Job{ID: "t2", Type: TypeTorrent}
	if err := m.attachCreationPolicy(ctx, tj, CreateOptions{Trackers: []string{"udp://a.example:1"}}); err != nil {
		t.Fatal(err)
	}
	if tj.SeedingPolicy.Mode != networkpolicy.SeedingModeUnlimited || !tj.SeedAfterComplete || len(tj.CustomTrackers) != 2 || tj.CustomTrackers[1] != "https://sub.example/announce" {
		t.Fatalf("settings-driven torrent policy: %+v", tj)
	}
	m.SetTrackerEntryProvider(&stubTrackerEntries{entries: []string{"not a url"}})
	err = m.attachCreationPolicy(ctx, &Job{ID: "t3", Type: TypeTorrent}, CreateOptions{})
	requireAppCode(t, err, ErrInvalidTrackerURL)
	m.SetTrackerEntryProvider(&stubTrackerEntries{err: errors.New("db")})
	if err := m.attachCreationPolicy(ctx, &Job{ID: "t4", Type: TypeTorrent}, CreateOptions{}); err != nil {
		t.Fatalf("subscription read failure is tolerated: %v", err)
	}

	// Invalid override and missing secret storage.
	up := int64(5)
	err = m.attachCreationPolicy(ctx, &Job{ID: "x", Type: TypeDownload}, CreateOptions{NetworkPolicy: &networkpolicy.JobNetworkPolicyOverride{UploadLimitBytesPerSecond: &up}})
	requireAppCode(t, err, ErrInvalidNetworkPolicy)
	pw := "secret"
	err = m.attachCreationPolicy(ctx, &Job{ID: "y", Type: TypeMedia}, CreateOptions{NetworkPolicy: &networkpolicy.JobNetworkPolicyOverride{ProxyPassword: &pw}})
	requireAppCode(t, err, ErrSecretStorageUnavailable)

	// Through CreateWithOptions the policy error is returned and nothing is persisted.
	if _, err := m.CreateWithOptions(ctx, "https://example.com/z.bin", CreateOptions{NetworkPolicy: &networkpolicy.JobNetworkPolicyOverride{UploadLimitBytesPerSecond: &up}}); err == nil {
		t.Fatal("create must surface the policy error")
	}
	jobs, _ := m.repo.List(ctx)
	if len(jobs) != 0 {
		t.Fatalf("no job may be persisted, got %d", len(jobs))
	}
}
