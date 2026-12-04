package job

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCov_GovernorSettersAndLimits(t *testing.T) {
	g := NewResourceGovernor(ResourceGovernorConfig{GlobalTransferLimit: 1, EngineLimits: map[string]int{"aria2": 1, "bad": 0}})
	if s := g.Snapshot(); s.GlobalTransferLimit != 1 || s.EngineLimits["aria2"] != 1 || s.EngineLimits["ytdlp"] != DefaultYtdlpEngineLimit {
		t.Fatalf("unexpected snapshot %+v", s)
	}
	if _, ok := g.Snapshot().EngineLimits["bad"]; ok {
		t.Fatal("non-positive engine limit must be dropped")
	}

	g.SetGlobalTransferLimit(5)
	if got := g.Snapshot().GlobalTransferLimit; got != 5 {
		t.Fatalf("global limit = %d, want 5", got)
	}
	g.SetGlobalTransferLimit(0)
	if got := g.Snapshot().GlobalTransferLimit; got != DefaultGlobalTransferLimit {
		t.Fatalf("global limit = %d, want default", got)
	}

	g.SetEngineLimit("", 9) // ignored
	g.SetEngineLimit("qbittorrent", 2)
	if got := g.Snapshot().EngineLimits["qbittorrent"]; got != 2 {
		t.Fatalf("engine limit = %d", got)
	}
	g.SetEngineLimit("qbittorrent", 0)
	if _, ok := g.Snapshot().EngineLimits["qbittorrent"]; ok {
		t.Fatal("zero limit must delete the engine limit")
	}
	if _, ok := g.Snapshot().EngineLimits[""]; ok {
		t.Fatal("empty engine name must be ignored")
	}

	g.SetFFmpegProcessingLimit(4)
	if got := g.Snapshot().FFmpegProcessingLimit; got != 4 {
		t.Fatalf("ffmpeg limit = %d", got)
	}
	g.SetFFmpegProcessingLimit(-1)
	if got := g.Snapshot().FFmpegProcessingLimit; got != DefaultFFmpegProcessingLimit {
		t.Fatalf("ffmpeg limit = %d", got)
	}
	g.SetMediaAnalysisLimit(0)
	if got := g.Snapshot().MediaAnalysisLimit; got != DefaultMediaAnalysisLimit {
		t.Fatalf("analysis limit = %d", got)
	}

	// Zero-valued internal limits fall back to defaults.
	raw := &ResourceGovernor{engineLimits: map[string]int{}, leases: map[string]*ResourceLease{}, activePerEngine: map[string]int{}}
	if raw.effectiveAnalysisLimit() != DefaultMediaAnalysisLimit || raw.effectiveProcessingLimit() != DefaultFFmpegProcessingLimit ||
		raw.effectiveGlobalTransferLimit() != DefaultGlobalTransferLimit {
		t.Fatal("zero internal limits must fall back to defaults")
	}
	// A dynamic function returning <= 0 falls back to the static limit.
	dyn := NewResourceGovernor(ResourceGovernorConfig{GlobalTransferLimit: 2}, func() int { return 0 })
	if got := dyn.Snapshot().GlobalTransferLimit; got != 2 {
		t.Fatalf("dynamic fallback = %d, want 2", got)
	}
}

func TestCov_GovernorTryAcquireBranches(t *testing.T) {
	g := NewResourceGovernor(ResourceGovernorConfig{GlobalTransferLimit: 3, EngineLimits: map[string]int{"aria2": 1}, FFmpegProcessingLimit: 1})
	if _, err := g.TryAcquire("", ResourceRequirements{}); err == nil {
		t.Fatal("empty job id must fail")
	}
	if _, err := g.TryAcquire("x", ResourceRequirements{MediaAnalysis: true, FFmpegProcessing: true}); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("expected invalid requirements, got %v", err)
	}
	l1, err := g.TryAcquire("a", ResourceRequirements{Engine: "aria2"})
	if err != nil {
		t.Fatal(err)
	}
	// Idempotent re-acquire returns the same lease; conflicting requirements error.
	if again, err := g.TryAcquire("a", ResourceRequirements{Engine: "aria2"}); err != nil || again != l1 {
		t.Fatalf("idempotent acquire failed: %v", err)
	}
	if _, err := g.TryAcquire("a", ResourceRequirements{MediaAnalysis: true}); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("expected lease conflict, got %v", err)
	}
	// Engine capacity full.
	if _, err := g.TryAcquire("b", ResourceRequirements{Engine: "aria2"}); !errors.Is(err, ErrResourceCapacityExceeded) || !strings.Contains(err.Error(), "engine") {
		t.Fatalf("expected engine capacity error, got %v", err)
	}
	// FFmpeg processing capacity.
	if _, err := g.TryAcquire("c", ResourceRequirements{Engine: "ytdlp", FFmpegProcessing: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.TryAcquire("d", ResourceRequirements{Engine: "other", FFmpegProcessing: true}); err == nil || !strings.Contains(err.Error(), "ffmpeg") {
		t.Fatalf("expected ffmpeg capacity error, got %v", err)
	}
	// Engine-less transfer counts only globally.
	if _, err := g.TryAcquire("e", ResourceRequirements{}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.TryAcquire("f", ResourceRequirements{}); err == nil || !strings.Contains(err.Error(), "global") {
		t.Fatalf("expected global capacity error, got %v", err)
	}
	snap := g.Snapshot()
	if snap.ActiveTransfers != 3 || snap.ActiveFFmpegProcessing != 1 || snap.ActivePerEngine["aria2"] != 1 {
		t.Fatalf("unexpected snapshot %+v", snap)
	}
	// Release paths.
	if g.Release("") || g.ReleaseLease(nil) || g.ReleaseLease(&ResourceLease{}) || g.ReleaseTransfer("") {
		t.Fatal("empty releases must be no-ops")
	}
	if g.ReleaseLease(&ResourceLease{JobID: "a"}) {
		t.Fatal("a foreign lease pointer must not release the held lease")
	}
	if !g.ReleaseTransfer("c") || g.Snapshot().ActiveFFmpegProcessing != 0 {
		t.Fatal("ReleaseTransfer must free ffmpeg capacity")
	}
	if !g.ReleaseLease(l1) || g.Release("a") {
		t.Fatal("lease release must succeed once")
	}
	// Analysis lease cannot be released by ReleaseTransfer.
	al, err := g.TryAcquire("m", ResourceRequirements{MediaAnalysis: true})
	if err != nil {
		t.Fatal(err)
	}
	if g.ReleaseTransfer("m") {
		t.Fatal("ReleaseTransfer must not free analysis lease")
	}
	if !g.ReleaseLease(al) {
		t.Fatal("analysis lease release failed")
	}
	// Counters never go negative even if manipulated.
	g.mu.Lock()
	g.leases["neg"] = &ResourceLease{JobID: "neg", Engine: "zz", GlobalTransfer: true, FFmpegProcessing: true}
	g.activeTransfers, g.activeFFmpegProcessing = 0, 0
	g.leases["nega"] = &ResourceLease{JobID: "nega", MediaAnalysis: true}
	g.activeAnalysis = 0
	g.mu.Unlock()
	g.Release("neg")
	g.Release("nega")
	s := g.Snapshot()
	if s.ActiveTransfers < 0 || s.ActiveFFmpegProcessing < 0 || s.ActivePerEngine["zz"] != 0 || s.ActiveAnalysis != 0 {
		t.Fatalf("counters went negative: %+v", s)
	}

	g.Stop()
	if _, err := g.TryAcquire("z", ResourceRequirements{}); !errors.Is(err, ErrGovernorClosed) {
		t.Fatalf("expected closed, got %v", err)
	}
	if _, err := g.WaitAcquireAnalysis(context.Background(), "z"); !errors.Is(err, ErrGovernorClosed) {
		t.Fatalf("expected closed, got %v", err)
	}
}

func TestCov_LeaseMatchesRequirements(t *testing.T) {
	cases := []struct {
		lease ResourceLease
		req   ResourceRequirements
		want  bool
	}{
		{ResourceLease{MediaAnalysis: true}, ResourceRequirements{MediaAnalysis: true}, true},
		{ResourceLease{MediaAnalysis: true, GlobalTransfer: true}, ResourceRequirements{MediaAnalysis: true}, false},
		{ResourceLease{GlobalTransfer: true, Engine: "a"}, ResourceRequirements{Engine: "a"}, true},
		{ResourceLease{GlobalTransfer: true, Engine: "a"}, ResourceRequirements{Engine: "b"}, false},
		{ResourceLease{GlobalTransfer: true, Engine: "a", FFmpegProcessing: true}, ResourceRequirements{Engine: "a"}, false},
	}
	for i, c := range cases {
		if got := c.lease.matchesRequirements(c.req); got != c.want {
			t.Errorf("case %d: got %v want %v", i, got, c.want)
		}
	}
}

func TestCov_WaitAcquireAnalysisBranches(t *testing.T) {
	g := NewResourceGovernor(ResourceGovernorConfig{MediaAnalysisLimit: 1})
	ctx := context.Background()
	if _, err := g.WaitAcquireAnalysis(ctx, ""); err == nil {
		t.Fatal("empty id must fail")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := g.WaitAcquireAnalysis(cancelled, "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled, got %v", err)
	}
	// Transfer lease held -> conflict.
	if _, err := g.TryAcquire("t", ResourceRequirements{Engine: "aria2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.WaitAcquireAnalysis(ctx, "t"); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
	first, err := g.WaitAcquireAnalysis(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := g.WaitAcquireAnalysis(ctx, "a1"); err != nil || again != first {
		t.Fatalf("held analysis lease must be returned, err=%v", err)
	}
	if ok, reason := g.CanAdmit(ResourceRequirements{MediaAnalysis: true}); ok || !strings.Contains(reason, "capacity full") {
		t.Fatalf("expected analysis capacity full, got %v %q", ok, reason)
	}

	// A waiter cancelled while queued is removed from the FIFO.
	wctx, wcancel := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() { _, err := g.WaitAcquireAnalysis(wctx, "w1"); errCh <- err }()
	waitForCondition(t, "w1 queued", func() bool { return analysisWaiterCount(g) == 1 })
	if ok, reason := g.CanAdmit(ResourceRequirements{MediaAnalysis: true}); ok || !strings.Contains(reason, "queue not empty") {
		t.Fatalf("expected queue-not-empty, got %q", reason)
	}
	if _, err := g.WaitAcquireAnalysis(ctx, "w1"); err == nil || !strings.Contains(err.Error(), "already waiting") {
		t.Fatalf("expected already-waiting, got %v", err)
	}
	wcancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled waiter, got %v", err)
	}
	if analysisWaiterCount(g) != 0 {
		t.Fatal("cancelled waiter must be removed")
	}

	// Raising the analysis limit wakes the next waiter in FIFO order.
	gotLease := make(chan *ResourceLease, 1)
	go func() { l, _ := g.WaitAcquireAnalysis(ctx, "w2"); gotLease <- l }()
	waitForCondition(t, "w2 queued", func() bool { return analysisWaiterCount(g) == 1 })
	g.SetMediaAnalysisLimit(2)
	if l := <-gotLease; l == nil || l.JobID != "w2" || !l.MediaAnalysis {
		t.Fatalf("w2 should be admitted, got %+v", l)
	}

	// Stop unparks a waiter with ErrGovernorClosed.
	go func() { _, err := g.WaitAcquireAnalysis(ctx, "w3"); errCh <- err }()
	waitForCondition(t, "w3 queued", func() bool { return analysisWaiterCount(g) == 1 })
	g.Stop()
	if err := <-errCh; !errors.Is(err, ErrGovernorClosed) {
		t.Fatalf("expected closed, got %v", err)
	}
	g.wakeNextAnalysisWaiterLocked() // closed: no-op, must not panic
}

func TestCov_ReconstructJob(t *testing.T) {
	g := NewResourceGovernor(DefaultResourceGovernorConfig())
	if g.ReconstructJob(nil) || g.ReconstructJob(&Job{}) {
		t.Fatal("nil/empty jobs are not reconstructed")
	}
	if g.ReconstructJob(&Job{ID: "s", Status: StatusSeeding}) || g.ReconstructJob(&Job{ID: "q", Status: StatusQueued}) {
		t.Fatal("seeding/queued must not consume capacity")
	}
	if !g.ReconstructJob(&Job{ID: "d", Status: StatusDownloading, Engine: "aria2"}) || !g.ReconstructJob(&Job{ID: "p", Status: StatusProcessing}) {
		t.Fatal("active jobs must be reconstructed")
	}
	if g.ReconstructJob(&Job{ID: "d", Status: StatusDownloading}) {
		t.Fatal("duplicate reconstruction must be skipped")
	}
	if s := g.Snapshot(); s.ActiveTransfers != 2 || s.ActivePerEngine["aria2"] != 1 || s.ActiveLeases != 2 {
		t.Fatalf("unexpected snapshot %+v", s)
	}
	if g.GetLease("missing") != nil || g.GetLease("d") == nil {
		t.Fatal("GetLease mismatch")
	}
}

func TestCov_PolicyComparisons(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cfg := DefaultAgingConfig()
	t0 := now.Add(-time.Minute)
	t1 := now.Add(-30 * time.Second)
	mk := func(id string, pos int64, prio JobPriority, enq, upd time.Time) *QueuedJob {
		return &QueuedJob{JobID: id, Position: pos, EnqueuedAt: enq, UpdatedAt: upd, Job: Job{Priority: prio}}
	}
	cases := []struct {
		name string
		a, b *QueuedJob
		cfg  AgingConfig
		want int
	}{
		{"both nil", nil, nil, cfg, 0},
		{"a nil", nil, mk("b", 1, JobPriorityNormal, t0, t0), cfg, 1},
		{"b nil", mk("a", 1, JobPriorityNormal, t0, t0), nil, cfg, -1},
		{"runnow a", mk("a", 0, JobPriorityLow, t0, t0), mk("b", 1, JobPriorityHigh, t0, t0), cfg, -1},
		{"runnow b", mk("a", 1, JobPriorityHigh, t0, t0), mk("b", 0, JobPriorityLow, t0, t0), cfg, 1},
		{"runnow pos", mk("a", -1, JobPriorityNormal, t0, t0), mk("b", 0, JobPriorityNormal, t0, t0), cfg, -1},
		{"runnow pos rev", mk("a", 0, JobPriorityNormal, t0, t0), mk("b", -1, JobPriorityNormal, t0, t0), cfg, 1},
		{"runnow updated", mk("a", 0, JobPriorityNormal, t0, t0), mk("b", 0, JobPriorityNormal, t0, t1), cfg, -1},
		{"runnow updated rev", mk("a", 0, JobPriorityNormal, t0, t1), mk("b", 0, JobPriorityNormal, t0, t0), cfg, 1},
		{"runnow enq", mk("a", 0, JobPriorityNormal, t0, t0), mk("b", 0, JobPriorityNormal, t1, t0), cfg, -1},
		{"runnow enq rev", mk("a", 0, JobPriorityNormal, t1, t0), mk("b", 0, JobPriorityNormal, t0, t0), cfg, 1},
		{"runnow id", mk("a", 0, JobPriorityNormal, t0, t0), mk("b", 0, JobPriorityNormal, t0, t0), cfg, -1},
		{"priority", mk("a", 1, JobPriorityHigh, t0, t0), mk("b", 1, JobPriorityLow, t0, t0), cfg, -1},
		{"priority rev", mk("a", 1, JobPriorityLow, t0, t0), mk("b", 1, JobPriorityHigh, t0, t0), cfg, 1},
		{"pos", mk("a", 1, JobPriorityNormal, t0, t0), mk("b", 2, JobPriorityNormal, t0, t0), cfg, -1},
		{"pos rev", mk("a", 2, JobPriorityNormal, t0, t0), mk("b", 1, JobPriorityNormal, t0, t0), cfg, 1},
		{"enq", mk("a", 1, JobPriorityNormal, t0, t0), mk("b", 1, JobPriorityNormal, t1, t0), AgingConfig{}, -1},
		{"enq rev", mk("a", 1, JobPriorityNormal, t1, t0), mk("b", 1, JobPriorityNormal, t0, t0), AgingConfig{}, 1},
		{"id", mk("b", 1, JobPriorityNormal, t0, t0), mk("a", 1, JobPriorityNormal, t0, t0), cfg, 1},
	}
	for _, c := range cases {
		if got := CompareQueuedJobs(c.a, c.b, now, c.cfg); (got < 0) != (c.want < 0) || (got > 0) != (c.want > 0) {
			t.Errorf("%s: got %d want %d", c.name, got, c.want)
		}
	}

	// Base priority breaks ties when aging equalises effective priority.
	aging := AgingConfig{AgingInterval: time.Second, AgingPointsPerInterval: 100, MaxAgingBonus: 100}
	fresh := mk("fresh", 5, JobPriorityNormal, now, now)
	aged := mk("aged", 1, JobPriorityLow, now.Add(-time.Hour), now)
	if got := CompareQueuedJobs(fresh, aged, now, aging); got >= 0 {
		t.Fatalf("higher base priority must win effective ties, got %d", got)
	}
	if got := CompareQueuedJobs(aged, fresh, now, aging); got <= 0 {
		t.Fatalf("reverse base tie, got %d", got)
	}

	if EffectivePriority(nil, now, cfg) != 0 || IsRunNow(nil) {
		t.Fatal("nil helpers must be zero-valued")
	}
	if AgingContribution(now.Add(time.Hour), now, cfg) != 0 {
		t.Fatal("future enqueue gives no bonus")
	}
	if SelectNextRunnable(nil, now, cfg) != nil {
		t.Fatal("empty select must be nil")
	}
	list := []QueuedJob{*mk("x", 3, JobPriorityLow, t0, t0), *mk("y", 2, JobPriorityHigh, t0, t0)}
	if got := SelectNextRunnable(list, now, cfg); got.JobID != "y" {
		t.Fatalf("expected y, got %s", got.JobID)
	}
	if PriorityScore("bogus") != PriorityScoreNormal {
		t.Fatal("unknown priority must score normal")
	}
	for p, want := range map[JobPriority]bool{JobPriorityLow: true, JobPriorityNormal: true, JobPriorityHigh: true, "urgent": false} {
		if ValidJobPriority(p) != want {
			t.Errorf("ValidJobPriority(%q) != %v", p, want)
		}
	}
}

func TestCov_ValidateSubtitleOptions(t *testing.T) {
	langs := make([]string, maxSubtitleLanguages+1)
	for i := range langs {
		langs[i] = "en"
	}
	caps := &SubtitleCapabilities{Tracks: []SubtitleTrack{{Language: "en", Manual: true}, {Language: "fr", Auto: true}}}
	cases := []struct {
		name    string
		opts    *SubtitleOptions
		caps    *SubtitleCapabilities
		wantErr string
	}{
		{"nil", nil, nil, ""},
		{"noop", &SubtitleOptions{}, nil, ""},
		{"bad mode", &SubtitleOptions{Languages: []string{"en"}, Mode: "inline"}, nil, "output mode"},
		{"bad format", &SubtitleOptions{Languages: []string{"en"}, Format: "ass"}, nil, "subtitle format"},
		{"too many", &SubtitleOptions{Languages: langs}, nil, "too many"},
		{"empty lang", &SubtitleOptions{Languages: []string{" "}}, nil, "empty subtitle"},
		{"dash", &SubtitleOptions{Languages: []string{"-x"}}, nil, "dash"},
		{"chars", &SubtitleOptions{Languages: []string{"en;rm"}}, nil, "invalid characters"},
		{"no translation", &SubtitleOptions{EnglishTranslation: true}, &SubtitleCapabilities{}, "unavailable"},
		{"auto only", &SubtitleOptions{Languages: []string{"fr"}}, caps, "automatic caption"},
		{"auto allowed", &SubtitleOptions{Languages: []string{"fr", "en", "de"}, IncludeAuto: true}, caps, ""},
		{"manual ok", &SubtitleOptions{Languages: []string{"en", "pt-BR"}, Mode: " EMBED ", Format: "VTT"}, caps, ""},
		{"translation ok", &SubtitleOptions{EnglishTranslation: true, Mode: "both"}, &SubtitleCapabilities{EnglishTranslationAvailable: true}, ""},
	}
	for _, c := range cases {
		err := ValidateSubtitleOptions(c.opts, c.caps)
		if c.wantErr == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", c.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: expected %q, got %v", c.name, c.wantErr, err)
		}
	}
	o := &SubtitleOptions{Languages: []string{"en"}}
	if err := ValidateSubtitleOptions(o, nil); err != nil || o.Mode != SubtitleModeSeparate || o.Format != SubtitleFormatSRT {
		t.Fatalf("defaults not applied: %+v %v", o, err)
	}
	o = &SubtitleOptions{Languages: []string{"en"}, Mode: " EMBED ", Format: "VTT"}
	if err := ValidateSubtitleOptions(o, nil); err != nil {
		t.Fatalf("valid options rejected: %v", err)
	}
	if o.Mode != SubtitleModeEmbed || o.Format != SubtitleFormatVTT {
		t.Fatalf("normalisation failed: %+v", o)
	}
}

func TestCov_ErrorTypes(t *testing.T) {
	inner := errors.New("boom")
	api := &EngineAPIError{Operation: "add", StatusCode: 500}
	if api.Error() != "engine add failed with status: 500" {
		t.Fatalf("got %q", api.Error())
	}
	tf := &TorrentFinalizeError{Kind: TorrentFinalizeCleanupFailure, Err: inner}
	if !strings.Contains(tf.Error(), "cleanup") || !errors.Is(tf, inner) {
		t.Fatalf("finalize error: %q", tf.Error())
	}
	h := &DispatchHandledError{Err: inner}
	if h.Error() != "boom" || !errors.Is(h, ErrDispatchFailureHandled) || !errors.Is(h, inner) || errors.Is(h, ErrDispatchPersistenceFailed) {
		t.Fatal("DispatchHandledError semantics wrong")
	}
	p := &DispatchPersistenceError{JobID: "j", Err: inner}
	if !strings.Contains(p.Error(), "job j") || !errors.Is(p, ErrDispatchPersistenceFailed) || !errors.Is(p, inner) {
		t.Fatal("DispatchPersistenceError semantics wrong")
	}
}
