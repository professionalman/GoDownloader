package nativehttp

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
)

func multiJob(id, src string, connections int) *job.Job {
	j := testJob(id, src)
	j.NetworkPolicy.DirectConnections = &networkpolicy.DirectConnectionPolicy{Split: connections, MaxConnectionsPerServer: connections, MinSplitSizeBytes: 1 << 20}
	return j
}

func rangeRequests(fs *fileServer) []string {
	var out []string
	for _, h := range fs.headers() {
		if r := h.Get("Range"); r != "" {
			out = append(out, r+" if-range="+h.Get("If-Range"))
		}
	}
	return out
}

func TestMultiConnectionDownload(t *testing.T) {
	content := randomBytes(t, 6<<20+5)
	fs := &fileServer{content: content, etag: `"m1"`, slow: true}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, st := testEngine()
	j := multiJob("job_multi", srv.URL+"/m.bin", 4)
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, content)
	size := int64(len(content)) / 4
	want := []string{
		fmt.Sprintf("bytes=%d-%d if-range=\"m1\"", size, 2*size-1),
		fmt.Sprintf("bytes=%d-%d if-range=\"m1\"", 2*size, 3*size-1),
		fmt.Sprintf("bytes=%d-%d if-range=\"m1\"", 3*size, int64(len(content))-1),
	}
	got := rangeRequests(fs)
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("missing range request %q in %q", w, got)
		}
	}
	// A connection that is finished first helps another one: it loads the end of that range.
	for _, g := range got {
		if !slices.ContainsFunc(want, func(w string) bool { return g[strings.Index(g, "-"):] == w[strings.Index(w, "-"):] }) &&
			!strings.Contains(g, fmt.Sprintf("-%d ", size-1)) {
			t.Errorf("unexpected range request %q in %q", g, got)
		}
	}
	st.mu.Lock()
	rows := st.seg[j.ID]
	st.mu.Unlock()
	if len(rows) != 1 || !rows[0].Completed {
		// the completed checkpoint is saved as a single finished range
		t.Fatalf("final checkpoint rows %+v", rows)
	}
}

func TestMultiConnectionPauseResumeEachRange(t *testing.T) {
	content := randomBytes(t, 4<<20)
	fs := &fileServer{content: content, etag: `"m2"`, hold: 512 << 10} // every connection stops in the middle of its range
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, st := testEngine()
	dir := t.TempDir()
	j := multiJob("job_mpause", srv.URL+"/p.bin", 4)
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes == 2<<20 })
	if err := e.Pause(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	fs.setHold(0)
	cp := st.get(j.ID)
	st.mu.Lock()
	rows := append([]job.HTTPCheckpointSegment(nil), st.seg[j.ID]...)
	st.mu.Unlock()
	if len(rows) != 4 {
		t.Fatalf("paused checkpoint rows %+v", rows)
	}
	staged, err := os.ReadFile(cp.StagingPath)
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, r := range rows {
		sum += r.VerifiedBytes
		// every byte a range claims is on disk and correct
		if string(staged[r.StartOffset:r.CurrentOffset]) != string(content[r.StartOffset:r.CurrentOffset]) {
			t.Fatalf("range %d claims bytes that are not on disk", r.SegmentIndex)
		}
	}
	if sum != cp.VerifiedBytes || sum == 0 {
		t.Fatalf("verified %d, sum of ranges %d", cp.VerifiedBytes, sum)
	}

	before := len(fs.headers())
	if err := e.Resume(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, content)
	resumed := fs.headers()[before:]
	for _, r := range rows {
		if r.CurrentOffset > r.EndOffset {
			continue
		}
		want := fmt.Sprintf("bytes=%d-%d", r.CurrentOffset, r.EndOffset)
		found := false
		for _, h := range resumed {
			found = found || (h.Get("Range") == want && h.Get("If-Range") == `"m2"`)
		}
		if !found {
			t.Errorf("range %d not resumed from %d", r.SegmentIndex, r.CurrentOffset)
		}
	}
}

func TestMultiConnectionFallsBackWhenServerIgnoresRanges(t *testing.T) {
	content := randomBytes(t, 3<<20)
	fs := &fileServer{content: content, etag: `"f"`, fakeRanges: true}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, st := testEngine()
	j := multiJob("job_fake", srv.URL+"/f.bin", 3)
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, content)
	if cp := st.get(j.ID); cp.VerifiedBytes != int64(len(content)) {
		t.Fatalf("checkpoint %+v", cp)
	}
}

func TestMultiConnectionRestartsWhenFileChanges(t *testing.T) {
	old := randomBytes(t, 4<<20)
	fs := &fileServer{content: old, etag: `"o"`, hold: 256 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, _ := testEngine()
	j := multiJob("job_mchange", srv.URL+"/c.bin", 4)
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes >= 512<<10 })
	_ = e.Pause(context.Background(), j)
	changed := randomBytes(t, 4<<20+3)
	fs.setContent(changed, `"n"`)
	fs.setHold(0)
	_ = e.Resume(context.Background(), j)
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, changed)
}

func TestMultiConnectionReattachAfterRestart(t *testing.T) {
	content := randomBytes(t, 4<<20)
	fs := &fileServer{content: content, etag: `"r"`, hold: 512 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e1, st := testEngine()
	dir := t.TempDir()
	j := multiJob("job_mre", srv.URL+"/r.bin", 4)
	j.WorkDir = dir
	if _, err := e1.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e1, j, func(s *job.EngineStatus) bool { return s.CompletedBytes >= 1<<20 })
	e1.Shutdown()
	fs.setHold(0)

	e2 := New(st)
	if s, err := e2.Status(context.Background(), j); err != nil || s.Status != job.StatusDownloading {
		t.Fatalf("re-attach %+v %v", s, err)
	}
	s := waitStatus(t, e2, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, content)
}

func TestPlanAndRebuildSegments(t *testing.T) {
	for _, whole := range [][]*segment{planSegments(10<<20, 1, 1<<20), planSegments(3<<20, 8, 2<<20), planSegments(5, 4, 1<<20)} {
		if len(whole) != 1 || whole[0].start != 0 {
			t.Fatal("must not split small files or single connections")
		}
	}
	segs := planSegments(10<<20+1, 4, 1<<20)
	if len(segs) != 4 || segs[0].start != 0 || segs[3].end != 10<<20 {
		t.Fatalf("plan %+v", segs)
	}
	for i := 1; i < len(segs); i++ {
		if segs[i].start != segs[i-1].end+1 {
			t.Fatal("ranges must be contiguous and non-overlapping")
		}
	}
	if got := planSegments(5<<20, 16, 2<<20); len(got) != 2 {
		t.Fatalf("min split caps the count: %d", len(got))
	}

	rows := []job.HTTPCheckpointSegment{
		{SegmentIndex: 0, StartOffset: 0, CurrentOffset: 50, EndOffset: 99},
		{SegmentIndex: 1, StartOffset: 100, CurrentOffset: 180, EndOffset: 199},
	}
	got := segmentsFromCheckpoint(rows, 200, 150)
	if got == nil || got[0].cur != 50 || got[1].cur != 100 {
		t.Fatalf("a head beyond the file size must restart its range: %+v", got)
	}
	bad := [][]job.HTTPCheckpointSegment{
		{rows[0]},
		{rows[1], rows[0]},
		{rows[0], {SegmentIndex: 1, StartOffset: 90, CurrentOffset: 90, EndOffset: 199}},
		{rows[0], {SegmentIndex: 1, StartOffset: 100, CurrentOffset: 300, EndOffset: 199}},
	}
	for i, b := range bad {
		if segmentsFromCheckpoint(b, 200, 200) != nil {
			t.Errorf("case %d must not be trusted", i)
		}
	}
	if segmentsFromCheckpoint(rows, 300, 300) != nil {
		t.Error("ranges that do not cover the file must not be trusted")
	}

	for _, c := range []struct {
		p        *networkpolicy.DirectConnectionPolicy
		n        int
		minSplit int64
	}{
		{nil, 1, defaultMinSplit},
		{&networkpolicy.DirectConnectionPolicy{Split: 5, MaxConnectionsPerServer: 1}, 1, defaultMinSplit},
		{&networkpolicy.DirectConnectionPolicy{Split: 8, MaxConnectionsPerServer: 4, MinSplitSizeBytes: 100}, 4, minSplitFloor},
		{&networkpolicy.DirectConnectionPolicy{Split: 40, MaxConnectionsPerServer: 40}, maxConnections, defaultMinSplit},
		{&networkpolicy.DirectConnectionPolicy{Split: 0}, 1, defaultMinSplit},
	} {
		n, ms := connectionsFor(c.p)
		if n != c.n || ms != c.minSplit {
			t.Errorf("connectionsFor(%+v) = %d, %d", c.p, n, ms)
		}
	}
}

// A multi-range checkpoint that cannot be rebuilt must never be resumed as one stream from its verified total (the
// bytes are spread over the file, not a prefix).
func TestUntrustedMultiCheckpointRestartsFromZero(t *testing.T) {
	content := []byte(strings.Repeat("q", 3000))
	fs := &fileServer{content: content, etag: `"q"`}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	dir := t.TempDir()
	staging := filepath.Join(dir, "q.bin"+partSuffix)
	_ = os.WriteFile(staging, make([]byte, 3000), 0o644) // zeros: nothing real was written at the start
	st := newMemStore()
	_ = st.SaveHTTPCheckpoint(context.Background(), &job.HTTPCheckpoint{JobID: "job_q", EffectiveURL: srv.URL + "/q.bin", ContentLength: 3000, VerifiedBytes: 1000, StagingPath: staging, RangeSupported: true, ETag: `"q"`},
		[]job.HTTPCheckpointSegment{
			{SegmentIndex: 0, StartOffset: 0, CurrentOffset: 0, EndOffset: 1499},
			{SegmentIndex: 1, StartOffset: 1500, CurrentOffset: 2500, EndOffset: 2999},
			{SegmentIndex: 2, StartOffset: 3000, CurrentOffset: 3000, EndOffset: 3100}, // does not fit the file
		})
	e := New(st)
	j := testJob("job_q", srv.URL+"/q.bin")
	if _, err := e.Start(context.Background(), j, dir); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	assertFile(t, s.OutputPath, content)
	if r := fs.headers()[0].Get("Range"); r != "" {
		t.Fatalf("resumed from an untrusted multi-range checkpoint: %s", r)
	}
}

// sizeStore records how large the staging file was whenever a checkpoint was saved.
type sizeStore struct {
	*memStore
	sizes []int64
}

func (s *sizeStore) SaveHTTPCheckpoint(ctx context.Context, cp *job.HTTPCheckpoint, segs []job.HTTPCheckpointSegment) error {
	size := int64(-1)
	if fi, err := os.Stat(cp.StagingPath); err == nil {
		size = fi.Size()
	}
	s.memStore.mu.Lock()
	s.sizes = append(s.sizes, size)
	s.memStore.mu.Unlock()
	return s.memStore.SaveHTTPCheckpoint(ctx, cp, segs)
}

// A checkpoint that claims more than was written is recognised by a staging file that is too short. The file may
// therefore get its full size only after the corrected plan was saved.
func TestPlanIsSavedBeforeTheFileGetsItsFullSize(t *testing.T) {
	content := randomBytes(t, 4<<20)
	fs := &fileServer{content: content, etag: `"g"`}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	dir := t.TempDir()
	st := &sizeStore{memStore: newMemStore()}
	mustComplete(t, download(t, New(st), multiJob("job_new", srv.URL+"/new.bin", 4), dir), content)
	if st.sizes[0] != 0 {
		t.Fatalf("a new file already had %d bytes when its plan was saved", st.sizes[0])
	}

	// The second half is claimed, but the file ends after the first quarter: a power cut lost the rest.
	dir = t.TempDir()
	staging := filepath.Join(dir, "cut.bin"+partSuffix)
	if err := os.WriteFile(staging, content[:1<<20], 0o644); err != nil {
		t.Fatal(err)
	}
	st = &sizeStore{memStore: newMemStore()}
	_ = st.memStore.SaveHTTPCheckpoint(context.Background(), &job.HTTPCheckpoint{
		JobID: "job_cut", EffectiveURL: srv.URL + "/cut.bin", ContentLength: 4 << 20, VerifiedBytes: 3 << 20, StagingPath: staging, RangeSupported: true, ETag: `"g"`,
	}, []job.HTTPCheckpointSegment{
		{SegmentIndex: 0, StartOffset: 0, CurrentOffset: 1 << 20, EndOffset: 2<<20 - 1},
		{SegmentIndex: 1, StartOffset: 2 << 20, CurrentOffset: 4 << 20, EndOffset: 4<<20 - 1},
	})
	mustComplete(t, download(t, New(st), multiJob("job_cut", srv.URL+"/cut.bin", 4), dir), content)
	if st.sizes[0] != 1<<20 {
		t.Fatalf("the short file had %d bytes when the corrected plan was saved", st.sizes[0])
	}
}

func TestMultiConnectionRangeRetriesAfterDrop(t *testing.T) {
	content := randomBytes(t, 4<<20)
	fs := &fileServer{content: content, etag: `"d"`, abortAfter: 300 << 10} // the first (range 0) connection drops
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, _ := testEngine()
	j := multiJob("job_mdrop", srv.URL+"/d.bin", 2)
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusCompleted {
		t.Fatalf("%+v", s)
	}
	assertFile(t, s.OutputPath, content)
	want := fmt.Sprintf("bytes=%d-%d if-range=\"d\"", 300<<10, (2<<20)-1)
	found := false
	for _, r := range rangeRequests(fs) {
		found = found || r == want
	}
	if !found {
		t.Fatalf("range 0 not resumed after the drop: %q", rangeRequests(fs))
	}
}

func TestMultiConnectionRangeErrorFails(t *testing.T) {
	content := randomBytes(t, 4<<20)
	fs := &fileServer{content: content, etag: `"x"`, hold: 512 << 10}
	srv := httptest.NewServer(fs)
	defer srv.Close()
	e, _ := testEngine()
	j := multiJob("job_mfail", srv.URL+"/x.bin", 2)
	if _, err := e.Start(context.Background(), j, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, e, j, func(s *job.EngineStatus) bool { return s.CompletedBytes > 0 })
	fs.mu.Lock()
	fs.status = 404 // the file disappears: range retries get 404
	fs.mu.Unlock()
	_ = e.Pause(context.Background(), j)
	_ = e.Resume(context.Background(), j)
	s := waitStatus(t, e, j, isDone)
	if s.Status != job.StatusFailed || s.Error != "The file was not found on the server (404)."+keptNotice {
		t.Fatalf("%+v", s)
	}
}
