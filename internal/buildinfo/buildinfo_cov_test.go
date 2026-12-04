package buildinfo

import "testing"

func TestCurrent_EmptyOrDevelVersionFallsBackCov(t *testing.T) {
	for _, v := range []string{"", "   ", "(devel)"} {
		withInjected(t, v, "", "true", "  production  ")
		info := Current()
		// Test binaries carry no module version, so the result must stay "(devel)" and never be guessed.
		if info.Version != "(devel)" {
			t.Fatalf("Version(%q) = %q", v, info.Version)
		}
		// Modified is only honoured together with an injected commit.
		if info.Dirty || info.CommitSource == "injected" {
			t.Fatalf("Modified without commit must be ignored: %+v", info)
		}
		if info.Configuration != "production" {
			t.Fatalf("configuration must be trimmed, got %q", info.Configuration)
		}
	}
}

func TestCurrent_WhitespaceAroundInjectedValuesCov(t *testing.T) {
	withInjected(t, " 1.2.3 ", "  abcdef1  ", " true ", "")
	info := Current()
	if info.Version != "1.2.3" || info.Commit != "abcdef1-dirty" || !info.Dirty || info.CommitSource != "injected" {
		t.Fatalf("info = %+v", info)
	}
}
