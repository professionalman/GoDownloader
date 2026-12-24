package nativehttp

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"downloader/internal/job"
)

// readBy092 is how version 0.9.2 reads the rows of a multi-connection checkpoint. A user who goes back to that version
// must be able to continue a download, so every plan the engine saves has to pass it.
func readBy092(rows []job.HTTPCheckpointSegment, total int64) bool {
	next := int64(0)
	for i, r := range rows {
		if r.SegmentIndex != i || r.StartOffset != next || r.EndOffset < r.StartOffset || r.CurrentOffset < r.StartOffset || r.CurrentOffset > r.EndOffset+1 {
			return false
		}
		next = r.EndOffset + 1
	}
	return next == total
}

func checkPlan(t *testing.T, p *rangePlan) {
	t.Helper()
	var next, written int64
	busy := map[int]bool{}
	for i, s := range p.segs {
		if s.start != next || s.end < s.start || s.cur < s.start || s.cur > s.end+1 {
			t.Fatalf("segment %d is broken: %+v (expected start %d)", i, *s, next)
		}
		if s.conn != noConn {
			if busy[s.conn] {
				t.Fatalf("connection %d works on two segments", s.conn)
			}
			busy[s.conn] = true
		}
		next = s.end + 1
		written += s.cur - s.start
	}
	if next != p.total || written != p.written {
		t.Fatalf("the plan covers %d of %d bytes and counts %d written instead of %d", next, p.total, p.written, written)
	}
}

// A connection that stays silent is replaced after a few seconds. When its successor stays silent as well, the server is
// slow to start, and taking turns faster than it can answer would never bring a single byte.
func TestSilentConnectionsAreReplacedMoreAndMoreSlowly(t *testing.T) {
	now := time.Unix(0, 0)
	p := newRangePlan([]*segment{newSegment(0, 0, 999)}, 1000)
	all := byteRange{0, 999}
	if p.accept(0, all, 0, now) == nil {
		t.Fatal("not accepted")
	}
	var pauses []time.Duration
	for conn, since := 1, now; conn <= 3; {
		now = now.Add(100 * time.Millisecond)
		if r, ok := p.propose(0, true, now); ok {
			if r != all || p.accept(conn, r, 0, now) == nil {
				t.Fatalf("connection %d was offered %v", conn, r)
			}
			pauses = append(pauses, now.Sub(since))
			conn, since = conn+1, now
		}
		if now.Sub(since) > time.Minute {
			t.Fatal("a silent connection was never replaced")
		}
	}
	if want := []time.Duration{silence, 2 * silence, 4 * silence}; !slices.Equal(pauses, want) {
		t.Fatalf("replaced after %v, want %v", pauses, want)
	}

	// Data that arrives in slow steps shows how much patience its connection needs.
	seg := p.segs[0]
	p.commit(3, seg, 10, now.Add(5*time.Second))
	if seg.silent(now.Add(5*time.Second+9*time.Second)) || !seg.silent(now.Add(5*time.Second+10*time.Second)) {
		t.Fatalf("patience is %s after a pause of 5 s", seg.patience)
	}
}

// TestRangePlanSimulation runs downloads with connections of random speed that are refused, break, fall silent and are
// restarted from their checkpoint, on a simulated clock. Whatever happens, the plan stays sound, a checkpoint claims
// only bytes that were written, and the download finishes.
func TestRangePlanSimulation(t *testing.T) {
	type conn struct {
		speed  float64 // bytes per second
		silent bool
		wait   time.Time
		asked  *byteRange
		seg    *segment
		at     int64 // offset of the next byte of the response
		end    int64 // last offset the response carries
		debt   float64
		rate   float64
	}
	const step = 100 * time.Millisecond
	for seed := range uint64(400) {
		rnd := rand.New(rand.NewPCG(seed, 92))
		total := 1 + rnd.Int64N(40_000)
		written := make([]bool, total)
		plan := newRangePlan(planSegments(total, 1+rnd.IntN(8), 1+rnd.Int64N(9_000)), total)
		conns := make([]*conn, 1+rnd.IntN(8))
		for i := range conns {
			conns[i] = &conn{speed: 50 + rnd.Float64()*4_000}
		}
		now := time.Unix(1_800_000_000, 0)
		steps := 0
		for ; !plan.complete(); steps++ {
			if steps > 40_000 {
				t.Fatalf("seed %d: not finished: %d of %d bytes", seed, plan.done(), total)
			}
			now = now.Add(step)
			for id, c := range conns {
				switch {
				case now.Before(c.wait):
				case c.seg == nil && c.asked == nil:
					if r, ok := plan.propose(c.rate, rnd.IntN(20) > 0, now); ok {
						if r.from < 0 || r.to < r.from || r.to >= total {
							t.Fatalf("seed %d: proposed %+v of %d", seed, r, total)
						}
						c.asked, c.wait = &r, now.Add(time.Duration(rnd.IntN(12))*step)
					}
				case c.asked != nil:
					r := *c.asked
					c.asked = nil
					if rnd.IntN(6) == 0 {
						plan.withdraw(r)
						c.wait = now.Add(time.Second)
						continue
					}
					if c.seg = plan.accept(id, r, c.rate, now); c.seg != nil {
						c.at, c.end, c.silent = r.from, r.to, rnd.IntN(12) == 0
						if rnd.IntN(8) == 0 {
							c.end = total - 1 // like the first response, which carries the whole file
						}
					}
				default:
					if rnd.IntN(120) == 0 {
						plan.release(id, c.seg) // the connection broke
						c.seg, c.wait = nil, now.Add(time.Second)
						continue
					}
					if c.silent && rnd.IntN(200) != 0 {
						continue
					}
					c.silent = false
					c.debt += c.speed * step.Seconds()
					for n := int64(c.debt); ; {
						pos, left := plan.room(id, c.seg)
						if left == 0 {
							next := plan.follow(id, c.seg, c.at, c.end, now)
							if next == nil {
								c.rate = c.speed
								plan.release(id, c.seg)
								c.seg = nil
								break
							}
							c.seg = next
							continue
						}
						k := min(n, left)
						if k == 0 {
							break
						}
						for i := pos; i < pos+k; i++ {
							written[i] = true
						}
						plan.commit(id, c.seg, k, now)
						c.at += k
						n -= k
						c.debt -= float64(k)
					}
				}
			}
			checkPlan(t, plan)
			if rnd.IntN(30) == 0 {
				rows, claimed := plan.checkpoint("job", now)
				if !readBy092(rows, total) {
					t.Fatalf("seed %d: version 0.9.2 cannot read %+v", seed, rows)
				}
				sum := int64(0)
				for _, r := range rows {
					sum += r.VerifiedBytes
					if slices.Contains(written[r.StartOffset:r.CurrentOffset], false) {
						t.Fatalf("seed %d: the checkpoint claims bytes that were never written: %+v", seed, r)
					}
				}
				if sum != claimed || claimed != plan.done() {
					t.Fatalf("seed %d: rows claim %d bytes, the checkpoint %d, the plan %d", seed, sum, claimed, plan.done())
				}
				if rnd.IntN(4) == 0 { // the application is restarted
					segs := segmentsFromCheckpoint(rows, total, total)
					if segs == nil {
						t.Fatalf("seed %d: own checkpoint refused: %+v", seed, rows)
					}
					plan = newRangePlan(segs, total)
					for _, c := range conns {
						*c = conn{speed: c.speed}
					}
				}
			}
		}
		if slices.Contains(written, false) {
			t.Fatalf("seed %d: complete, but not every byte was written", seed)
		}
	}
}

func TestRangePlanDividesBySpeed(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	tick := func(p *rangePlan, id int, s *segment, bytes int64, d time.Duration) {
		now = now.Add(d)
		p.commit(id, s, bytes, now)
	}

	p := newRangePlan([]*segment{newSegment(0, 0, 999), newSegment(1000, 1000, 1999)}, 2000)
	first, ok := p.propose(0, true, now)
	if !ok || first != (byteRange{0, 999}) {
		t.Fatalf("untouched work comes first: %+v", first)
	}
	if second, ok := p.propose(0, true, now); !ok || second != (byteRange{1000, 1999}) {
		t.Fatalf("a range that was asked for must not be asked for twice: %+v", second)
	}
	if r, ok := p.propose(0, true, now); ok {
		t.Fatalf("nothing is left to ask for, got %+v", r)
	}
	if again, ok := p.propose(0, true, now.Add(answerTime)); !ok || again != first {
		t.Fatalf("a request without an answer must not block its range forever: %+v", again)
	}

	p = newRangePlan([]*segment{newSegment(0, 0, 9999)}, 10_000)
	a := p.accept(0, byteRange{0, 9999}, 0, now)
	tick(p, 0, a, 100, 500*time.Millisecond)
	if _, ok := p.propose(0, true, now); ok {
		t.Fatal("no part may be taken over before the speed is known")
	}
	tick(p, 0, a, 900, 500*time.Millisecond) // 1000 bytes in 1 s, 9000 left
	if _, ok := p.propose(0, false, now); ok {
		t.Fatal("dividing was not allowed")
	}
	r, ok := p.propose(2000, true, now) // twice as fast: takes two thirds of the rest
	if !ok || r != (byteRange{4000, 9999}) {
		t.Fatalf("divided by speed: %+v", r)
	}
	b := p.accept(1, r, 2000, now)
	checkPlan(t, p)
	if _, left := p.room(0, a); left != 3000 {
		t.Fatalf("the first connection still wants %d bytes", left)
	}
	if done := p.commit(0, a, 5000, now); done != 4000 {
		t.Fatalf("bytes beyond the moved end were counted: %d", done)
	}
	tick(p, 1, b, 4500, time.Second)
	if _, ok := p.propose(4500, true, now); ok {
		t.Fatal("1500 bytes at 4500 per second: not worth a request")
	}

	// A silent connection loses everything it has left, but not at the first hiccup.
	if _, ok := p.propose(1000, true, now.Add(silence-time.Millisecond)); ok {
		t.Fatal("taken over too early")
	}
	now = now.Add(silence)
	if r, ok = p.propose(1000, true, now); !ok || r != (byteRange{8500, 9999}) {
		t.Fatalf("silent connection: %+v %v", r, ok)
	}
	c := p.accept(2, r, 1000, now)
	if c == nil || c.conn != 2 {
		t.Fatal("the range of the silent connection was not handed over")
	}
	if _, left := p.room(1, b); left != 0 {
		t.Fatal("the silent connection still believes it owns the range")
	}
	p.commit(2, c, 1500, now)
	if !p.complete() {
		t.Fatal("not complete")
	}

	// An answer that comes too late is not used.
	p = newRangePlan([]*segment{newSegment(0, 0, 9999)}, 10_000)
	a = p.accept(0, byteRange{0, 9999}, 0, now)
	tick(p, 0, a, 1000, time.Second)
	r, _ = p.propose(0, true, now)
	tick(p, 0, a, 5000, time.Second)
	if r.from != 5500 || p.accept(1, r, 0, now) != nil {
		t.Fatalf("a range that is already being received was handed out: %+v", r)
	}
	checkPlan(t, p)
}
