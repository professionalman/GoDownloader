package main

import (
	"testing"

	"downloader/internal/buildinfo"
	"downloader/internal/releasever"
)

// Every build file that repeats the application version (Windows version resources, the application manifest, the
// NSIS installer script, the Windows build task) agrees with build/config.yml. Change versions with
// `go run ./tools/release setversion -version X.Y.Z`.
func TestSourceMetadata_VersionConsistency(t *testing.T) {
	release, problems, err := releasever.Check("../..")
	if err != nil {
		t.Fatal(err)
	}
	if err := releasever.Validate(release.Version); err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
	// Hard invariant: a source build (no -ldflags) reports "(devel)", so it never offers or applies updates.
	if current := buildinfo.Current().Version; current != "(devel)" {
		t.Errorf("expected source buildinfo.Current().Version to be (devel), got %q", current)
	}
}
