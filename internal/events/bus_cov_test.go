package events

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"downloader/internal/job"
)

func seqEvent(seq int64) job.Event {
	return job.Event{Sequence: seq, Type: job.EventJobUpdated, Data: map[string]int64{"n": seq}}
}

func TestReplayBufferEdgeCasesCov(t *testing.T) {
	for _, c := range []int{0, -5} {
		rb := NewReplayBuffer(c)
		if rb.Capacity() != 256 {
			t.Fatalf("capacity(%d) = %d", c, rb.Capacity())
		}
	}
	rb := NewReplayBuffer(8)
	if rb.Capacity() != 8 || rb.LatestSequence() != 0 || rb.OldestSequence() != 0 || rb.Len() != 0 {
		t.Fatalf("empty buffer state wrong")
	}
	if ev, ok := rb.GetEventsAfter(0); ok || ev != nil {
		t.Fatalf("empty GetEventsAfter = %v %v", ev, ok)
	}
	rb.Push(job.Event{Sequence: 0})
	rb.Push(job.Event{Sequence: -1})
	if rb.Len() != 0 {
		t.Fatal("non-positive sequences must be ignored")
	}
	// Non-contiguous content: 3,4,6
	for _, s := range []int64{3, 4, 6} {
		rb.Push(seqEvent(s))
	}
	if rb.OldestSequence() != 3 || rb.LatestSequence() != 6 {
		t.Fatalf("oldest/latest = %d/%d", rb.OldestSequence(), rb.LatestSequence())
	}
	cases := []struct {
		cursor int64
		ok     bool
		first  int64
		n      int
	}{
		{6, true, 0, 0},  // up to date
		{7, false, 0, 0}, // ahead
		{1, false, 0, 0}, // older than buffer
		{2, false, 0, 0}, // bridges to 3 but gap 4->6
		{4, false, 0, 0}, // seq 5 missing -> startIdx -1
		{5, true, 6, 1},  // 6 is contiguous tail
	}
	for _, tc := range cases {
		ev, ok := rb.GetEventsAfter(tc.cursor)
		if ok != tc.ok || len(ev) != tc.n {
			t.Fatalf("cursor %d: ok=%v len=%d", tc.cursor, ok, len(ev))
		}
		if tc.n > 0 && ev[0].Sequence != tc.first {
			t.Fatalf("cursor %d: first=%d", tc.cursor, ev[0].Sequence)
		}
	}
}

func TestInMemoryBusNilReplayAndAccessorCov(t *testing.T) {
	bus := NewInMemoryBusWithCapacity(4)
	if bus.ReplayBuffer() == nil || bus.ReplayBuffer().Capacity() != 4 {
		t.Fatal("replay buffer accessor wrong")
	}
	bus.Publish(seqEvent(1))
	if bus.LatestSequence() != 1 || bus.ReplayBuffer().Len() != 1 {
		t.Fatal("publish did not record")
	}
	bare := &InMemoryBus{subscribers: map[<-chan job.Event]chan job.Event{}}
	bare.Publish(seqEvent(1)) // must not panic without a replay buffer
	if ev, ok := bare.GetEventsAfter(0); ok || ev != nil {
		t.Fatal("nil replay must report no replay")
	}
	if bare.LatestSequence() != 0 || bare.ReplayBuffer() != nil {
		t.Fatal("nil replay latest must be 0")
	}
	// Unsubscribing an unknown channel is a no-op.
	bare.Unsubscribe(make(chan job.Event))
}

// scriptedBus delivers a fixed set of events then closes the subscription.
type scriptedBus struct {
	events       []job.Event
	unsubscribed bool
}

func (b *scriptedBus) Publish(job.Event) {}
func (b *scriptedBus) Subscribe() <-chan job.Event {
	ch := make(chan job.Event, len(b.events))
	for _, e := range b.events {
		ch <- e
	}
	close(ch)
	return ch
}
func (b *scriptedBus) Unsubscribe(<-chan job.Event) { b.unsubscribed = true }

func TestSSEClosedSubscriptionAndUnsequencedCov(t *testing.T) {
	bus := &scriptedBus{events: []job.Event{
		{Type: "progress", Data: map[string]int{"p": 1}},
		{Type: "bad", Data: func() {}}, // unmarshalable: skipped
		seqEvent(1),
		seqEvent(1), // duplicate: skipped
		seqEvent(2),
	}}
	rec := httptest.NewRecorder()
	NewSSEHandler(bus).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/events", nil))
	if !bus.unsubscribed {
		t.Fatal("handler must unsubscribe when the channel closes")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type = %q", ct)
	}
	body := rec.Body.String()
	want := ": heartbeat\n\n" +
		"event: progress\ndata: {\"p\":1}\n\n" +
		"id: 1\nevent: job.updated\ndata: {\"n\":1}\n\n" +
		"id: 2\nevent: job.updated\ndata: {\"n\":2}\n\n"
	if body != strings.Replace(want, "job.updated", job.EventJobUpdated, -1) {
		t.Fatalf("body = %q", body)
	}
}

type plainWriter struct {
	header http.Header
	code   int
	buf    bytes.Buffer
}

func (w *plainWriter) Header() http.Header         { return w.header }
func (w *plainWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *plainWriter) WriteHeader(code int)        { w.code = code }

func TestSSERequiresFlusherCov(t *testing.T) {
	w := &plainWriter{header: http.Header{}}
	NewSSEHandler(NewInMemoryBus()).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil))
	if w.code != http.StatusInternalServerError || !strings.Contains(w.buf.String(), "streaming unsupported") {
		t.Fatalf("code=%d body=%q", w.code, w.buf.String())
	}
}

func TestSSELastEventIDUsesBusSequenceCov(t *testing.T) {
	cases := []struct {
		name       string
		header     string
		query      string
		wantSync   string
		wantEvents []string
	}{
		{"header replay", "1", "", "", []string{"id: 2\n", "id: 3\n"}},
		{"query overrides header", "1", "3", "", nil},
		{"invalid header ignored", "abc", "", "", nil},
		{"ahead of bus", "9", "", "cursor_ahead_of_server", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus := NewInMemoryBus()
			for i := int64(1); i <= 3; i++ {
				bus.Publish(seqEvent(i))
			}
			target := "/events"
			if tc.query != "" {
				target += "?cursor=" + tc.query
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			if tc.header != "" {
				req.Header.Set("Last-Event-ID", tc.header)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel() // the loop exits immediately after replay
			rec := httptest.NewRecorder()
			NewSSEHandler(bus).ServeHTTP(rec, req.WithContext(ctx))
			body := rec.Body.String()
			if tc.wantSync != "" {
				if !strings.Contains(body, "event: "+job.EventSyncRequired) || !strings.Contains(body, tc.wantSync) || !strings.Contains(body, `"cursor":3`) {
					t.Fatalf("body = %q", body)
				}
				return
			}
			if strings.Contains(body, job.EventSyncRequired) {
				t.Fatalf("unexpected sync: %q", body)
			}
			for _, w := range tc.wantEvents {
				if !strings.Contains(body, w) {
					t.Fatalf("missing %q in %q", w, body)
				}
			}
			if tc.wantEvents == nil && strings.Contains(body, "id: ") {
				t.Fatalf("unexpected replay: %q", body)
			}
		})
	}
}

func TestEmitSyncRequiredWithoutFlusherCov(t *testing.T) {
	var buf bytes.Buffer
	NewSSEHandler(nil).emitSyncRequired(&buf, nil, 7, "why")
	want := "event: " + job.EventSyncRequired + "\ndata: {\"cursor\":7,\"reason\":\"why\"}\n\n"
	if buf.String() != want {
		t.Fatalf("got %q", buf.String())
	}
}
