package nativehttp

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"downloader/internal/job"
	"downloader/internal/osfile"
)

// While a download with several connections runs, its file is sparse: otherwise the first write near the end makes
// Windows fill everything before it with zeros. The finished file is an ordinary one.
func TestStagingFileIsSparseOnlyWhileDownloading(t *testing.T) {
	content := randomBytes(t, 6<<20)
	fs := &fileServer{content: content, etag: `"s"`, hold: 512 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, st := testEngine()
	dir := t.TempDir()
	j := multiJob("job_sparse", srv.URL+"/f.bin", 4)
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes >= 1<<20 })
	_ = e.Pause(context.Background(), j)
	staging := st.get(j.ID).StagingPath
	if !osfile.IsSparse(staging) {
		t.Skip("the volume of the temporary folder does not support sparse files")
	}
	if n := unwrittenAllocation(staging, 1<<20); n != 0 {
		t.Fatalf("a sparse file reserves nothing, got %d", n)
	}
	fs.setHold(0)
	mustComplete(t, download(t, e, j, dir), content)
	if osfile.IsSparse(filepath.Join(dir, "f.bin")) {
		t.Fatal("the finished file is still marked as sparse")
	}
}

// Versions up to 0.9.2 reserved the full size at the start. That space must not be asked for a second time.
func TestSpaceReservedByOlderVersionsCounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.part")
	if err := os.WriteFile(path, make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := unwrittenAllocation(path, 300); n != 700 {
		t.Fatalf("reserved %d", n)
	}
	if n := unwrittenAllocation(path+"x", 300); n != 0 {
		t.Fatalf("missing file: %d", n)
	}
}
