package job

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"downloader/internal/networkpolicy"
	"downloader/internal/securestore"
	"downloader/internal/settings"
)

// unreadableSecrets is the storage of a damaged database; without it Settings cannot be read either.
type unreadableSecrets struct{ securestore.Repository }

func (unreadableSecrets) HasSecret(context.Context, string, string, string) (bool, error) {
	return false, errors.New("disk")
}

func testSecretStore(t *testing.T, repo securestore.Repository) *securestore.Store {
	t.Helper()
	t.Setenv("V0.7_SETTINGS_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	cipher, err := securestore.NewFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	return securestore.NewStore(repo, cipher)
}

type funcAnalyzer struct {
	dummyEngine
	fn func(ctx context.Context, url string) (*MediaInfo, error)
}

func (a *funcAnalyzer) Analyze(ctx context.Context, url string) (*MediaInfo, error) {
	return a.fn(ctx, url)
}

type policyAnalyzer struct {
	funcAnalyzer
	gotPolicy *networkpolicy.RuntimePolicy
}

func (a *policyAnalyzer) AnalyzeWithPolicy(ctx context.Context, url string, p *networkpolicy.RuntimePolicy) (*MediaInfo, error) {
	a.gotPolicy = p
	return a.fn(ctx, url)
}

func TestCov_AnalyzeMediaBranches(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, eng IEngine) (*Manager, *fakeJobRepository, *fakeEventBus) {
		m, _, bus, cleanup, _ := setupManagerTest(t)
		t.Cleanup(cleanup)
		m.engines.(*fakeEngineRegistry).engines["ytdlp"] = eng
		repo := m.repo.(*fakeJobRepository)
		_ = repo.Create(ctx, &Job{ID: "m", Type: TypeMedia, Engine: "ytdlp", Name: "fallback-name", Status: StatusAnalyzing})
		return m, repo, bus
	}
	formats := &MediaInfo{Formats: []MediaFormat{{FormatID: "1"}}}

	t.Run("missing and non-analyzing jobs are ignored", func(t *testing.T) {
		calls := 0
		m, repo, bus := setup(t, &funcAnalyzer{fn: func(context.Context, string) (*MediaInfo, error) { calls++; return formats, nil }})
		m.analyzeMedia(ctx, "ghost", "u")
		_ = repo.Update(ctx, &Job{ID: "m", Type: TypeMedia, Status: StatusQueued})
		m.analyzeMedia(ctx, "m", "u")
		if calls != 0 || len(bus.events) != 0 {
			t.Fatal("no probe expected")
		}
	})

	t.Run("duplicate worker aborts", func(t *testing.T) {
		calls := 0
		m, _, _ := setup(t, &funcAnalyzer{fn: func(context.Context, string) (*MediaInfo, error) { calls++; return formats, nil }})
		w, ok := m.registerAnalysisWorker("m", func() {})
		if !ok {
			t.Fatal("register failed")
		}
		m.analyzeMedia(ctx, "m", "u")
		m.unregisterAnalysisWorker("m", w)
		if calls != 0 {
			t.Fatal("duplicate worker must not probe")
		}
	})

	t.Run("empty info fails", func(t *testing.T) {
		m, repo, bus := setup(t, &funcAnalyzer{fn: func(context.Context, string) (*MediaInfo, error) { return nil, nil }})
		m.analyzeMedia(ctx, "m", "u")
		got, _ := repo.GetByID(ctx, "m")
		if got.Status != StatusFailed || !strings.Contains(got.Error, "empty information") || countEvents(bus, EventJobFailed, "m") != 1 {
			t.Fatalf("expected FAILED, got %+v", got)
		}
	})

	t.Run("empty title falls back to job name", func(t *testing.T) {
		m, repo, bus := setup(t, &funcAnalyzer{fn: func(context.Context, string) (*MediaInfo, error) { return formats, nil }})
		m.analyzeMedia(ctx, "m", "u")
		got, _ := repo.GetByID(ctx, "m")
		if got.Status != StatusAwaitingSelection || got.Name != "fallback-name" || countEvents(bus, EventJobUpdated, "m") != 1 {
			t.Fatalf("unexpected %+v", got)
		}
	})

	t.Run("concurrent transition wins over commit", func(t *testing.T) {
		var repo *fakeJobRepository
		m, r, bus := setup(t, &funcAnalyzer{fn: func(context.Context, string) (*MediaInfo, error) {
			repo.mu.Lock()
			repo.jobs["m"].Status = StatusCancelled
			repo.mu.Unlock()
			return formats, nil
		}})
		repo = r
		m.analyzeMedia(ctx, "m", "u")
		if got, _ := repo.GetByID(ctx, "m"); got.Status != StatusCancelled || len(bus.events) != 0 {
			t.Fatalf("cancel must win: %+v", got)
		}
	})

	t.Run("policy analyzer receives runtime policy", func(t *testing.T) {
		pa := &policyAnalyzer{funcAnalyzer: funcAnalyzer{fn: func(context.Context, string) (*MediaInfo, error) {
			return &MediaInfo{Title: "T", Formats: formats.Formats}, nil
		}}}
		m, repo, _ := setup(t, pa)
		m.analyzeMedia(ctx, "m", "u")
		got, _ := repo.GetByID(ctx, "m")
		if got.Status != StatusAwaitingSelection || got.Name != "T" || pa.gotPolicy == nil {
			t.Fatalf("policy analysis failed: %+v policy=%v", got, pa.gotPolicy)
		}
	})

	t.Run("policy resolution failure fails analysis", func(t *testing.T) {
		pa := &policyAnalyzer{funcAnalyzer: funcAnalyzer{fn: func(context.Context, string) (*MediaInfo, error) { return formats, nil }}}
		m, repo, _ := setup(t, pa)
		m.SetSettingsService(settings.NewSettingsService(&applicationResultSettingsRepository{}, t.TempDir(), t.TempDir(), testSecretStore(t, unreadableSecrets{})))
		m.analyzeMedia(ctx, "m", "u")
		got, _ := repo.GetByID(ctx, "m")
		if got.Status != StatusFailed || pa.gotPolicy != nil {
			t.Fatalf("policy failure must fail without probing: %+v", got)
		}
	})

	t.Run("probe error fails analysis", func(t *testing.T) {
		m, repo, _ := setup(t, &funcAnalyzer{fn: func(context.Context, string) (*MediaInfo, error) { return nil, errors.New("HTTP 403") }})
		m.analyzeMedia(ctx, "m", "u")
		got, _ := repo.GetByID(ctx, "m")
		if got.Status != StatusFailed || !strings.Contains(got.Error, "HTTP 403") {
			t.Fatalf("unexpected %+v", got)
		}
	})

	t.Run("engine without analyzer support", func(t *testing.T) {
		m, repo, _ := setup(t, &dummyEngine{})
		m.analyzeMedia(ctx, "m", "u")
		got, _ := repo.GetByID(ctx, "m")
		if got.Status != StatusFailed || !strings.Contains(got.Error, "does not support") {
			t.Fatalf("unexpected %+v", got)
		}
	})

	t.Run("governor admission error fails analysis", func(t *testing.T) {
		m, repo, _ := setup(t, &funcAnalyzer{fn: func(context.Context, string) (*MediaInfo, error) { return formats, nil }})
		gov := NewResourceGovernor(DefaultResourceGovernorConfig())
		_, _ = gov.TryAcquire("m", ResourceRequirements{Engine: "ytdlp"}) // transfer lease -> conflict
		m.SetResourceGovernor(gov)
		m.analyzeMedia(ctx, "m", "u")
		got, _ := repo.GetByID(ctx, "m")
		if got.Status != StatusFailed || !strings.Contains(got.Error, "analysis slot") {
			t.Fatalf("unexpected %+v", got)
		}
	})

	t.Run("closed governor leaves job analyzing", func(t *testing.T) {
		m, repo, _ := setup(t, &funcAnalyzer{fn: func(context.Context, string) (*MediaInfo, error) { return formats, nil }})
		gov := NewResourceGovernor(DefaultResourceGovernorConfig())
		gov.Stop()
		m.SetResourceGovernor(gov)
		m.analyzeMedia(ctx, "m", "u")
		if got, _ := repo.GetByID(ctx, "m"); got.Status != StatusAnalyzing {
			t.Fatalf("closed governor must leave the job analyzing, got %s", got.Status)
		}
	})
}
