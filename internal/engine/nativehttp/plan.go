package nativehttp

import (
	"math"
	"sync"
	"time"

	"downloader/internal/job"
)

// The range plan of one multi-connection download: which bytes are written, and which connection works on which part.
//
// The parts (segments) are ordered, never overlap and always cover the whole file, so the plan can be saved at any
// moment. A connection first asks the server for a range and takes it over only when the server really sends it
// (propose, then accept). A server that refuses extra connections therefore never costs the working ones anything:
// until the answer arrives the range stays with, or stays reachable for, the connection that is already receiving
// data. That matters most for links that work only once.
//
// When nothing is left to start, a free connection takes over the end of the part that would finish last. The split
// follows the measured speeds, so both connections finish at about the same time, and a connection that stopped
// receiving data loses its whole remainder instead of holding up the end of the download.

const (
	noConn = -1
	// speedWindow is the time over which a connection's speed is measured.
	speedWindow = time.Second
	// worthSaving is the time another connection must save to justify one more request to the server.
	worthSaving = time.Second
	// answerTime is how long a requested range is kept from the other connections while the server does not answer.
	answerTime = 10 * time.Second
	// silence is how long a connection may at least receive nothing before a free one asks for everything it has left.
	silence = 3 * time.Second
)

// byteRange is an inclusive range of file offsets.
type byteRange struct{ from, to int64 }

// segment is one part of the file, [start, end] inclusive. Bytes [start, cur) are written (not necessarily flushed).
type segment struct {
	start, end, cur int64
	conn            int // the connection working on it, or noConn

	dataAt     time.Time // when data last arrived
	sampleAt   time.Time
	sampleFrom int64
	speed      float64 // bytes per second over the last full window; 0 = not known yet
	// patience is how long the connection may stay silent. It grows with the pauses the server is seen to make, and when
	// changing the connection did not help: otherwise a server that always starts late would never deliver a byte.
	patience time.Duration
}

func newSegment(start, cur, end int64) *segment {
	return &segment{start: start, cur: cur, end: end, conn: noConn}
}

func (s *segment) done() bool { return s.cur > s.end }

// take puts conn to work on s. rate is the speed it reached before (0 = unknown); it stands in until the first window
// has passed.
func (s *segment) take(conn int, rate float64, now time.Time) {
	s.conn = conn
	s.speed, s.dataAt, s.sampleAt, s.sampleFrom = rate, now, now, s.cur
}

// silent reports whether the segment's connection stopped receiving data.
func (s *segment) silent(now time.Time) bool { return now.Sub(s.dataAt) >= max(silence, s.patience) }

// rate is the current speed of the segment's connection; known is false until one window has passed.
func (s *segment) rate(now time.Time) (bytesPerSecond float64, known bool) {
	if elapsed := now.Sub(s.sampleAt); elapsed >= speedWindow {
		// The running window is overdue, so little or nothing arrived lately: the last figure no longer holds.
		return float64(s.cur-s.sampleFrom) / elapsed.Seconds(), true
	}
	return s.speed, s.speed > 0
}

type request struct {
	byteRange
	at time.Time
}

type rangePlan struct {
	mu      sync.Mutex
	segs    []*segment
	total   int64
	written int64
	asked   []request     // sent to the server, not answered yet
	changed chan struct{} // closed when a range became free
}

func newRangePlan(segs []*segment, total int64) *rangePlan {
	p := &rangePlan{segs: segs, total: total, changed: make(chan struct{})}
	for _, s := range segs {
		p.written += s.cur - s.start
	}
	return p
}

// propose picks the range a free connection should ask for next. rate is the speed that connection reached so far (0 =
// unknown). divide allows it to take over a part of what another connection is working on. ok is false when no request
// is worth its cost at the moment.
func (p *rangePlan) propose(rate float64, divide bool, now time.Time) (r byteRange, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	best := worthSaving.Seconds()
	for _, s := range p.segs {
		last := p.unaskedEnd(s, now)
		left := last + 1 - s.cur
		if left <= 0 {
			continue
		}
		if s.conn == noConn {
			r, ok = byteRange{s.cur, last}, true
			break // work nobody has started comes first
		}
		share, saved := 1.0, math.Inf(1)
		if speed, known := s.rate(now); !divide || !known {
			continue
		} else if !s.silent(now) {
			if speed == 0 {
				continue
			}
			// Divide the rest in proportion to the two speeds.
			share = 0.5
			if rate > 0 {
				share = rate / (rate + speed)
			}
			saved = float64(left) / speed * share
		}
		if saved < best || (ok && saved == best) {
			continue
		}
		best = saved
		r, ok = byteRange{last + 1 - max(1, int64(float64(left)*share)), last}, true
	}
	if ok {
		p.asked = append(p.asked, request{r, now})
	}
	return r, ok
}

// unaskedEnd is the last byte of s that no other connection has asked the server for.
func (p *rangePlan) unaskedEnd(s *segment, now time.Time) int64 {
	end := s.end
	for _, a := range p.asked {
		if a.from <= end && a.to >= s.cur && now.Sub(a.at) < answerTime {
			end = a.from - 1
		}
	}
	return end
}

// withdraw forgets a request the server did not answer with the range.
func (p *rangePlan) withdraw(r byteRange) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.forget(r)
	p.wake()
}

func (p *rangePlan) forget(r byteRange) {
	for i, a := range p.asked {
		if a.byteRange == r {
			p.asked = append(p.asked[:i], p.asked[i+1:]...)
			return
		}
	}
}

// accept gives conn the range it asked for, now that the server sends it. It returns nil when the range is no longer
// needed because the connection working there got to it first.
func (p *rangePlan) accept(conn int, r byteRange, rate float64, now time.Time) *segment {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.forget(r)
	i := p.find(r.from)
	s := p.segs[i]
	if s.cur > r.from || s.done() {
		return nil
	}
	if s.conn != noConn && s.cur == r.from && !s.silent(now) {
		return nil // the connection working there has just arrived at the range
	}
	if rest := s.end; r.to < rest {
		// Only a part of the segment was asked for; what follows stays free for others.
		p.insert(i+1, newSegment(r.to+1, r.to+1, rest))
		s.end = r.to
	}
	if s.start != r.from && (s.conn != noConn || s.cur < r.from) {
		n := newSegment(r.from, r.from, s.end)
		s.end = r.from - 1
		p.insert(i+1, n)
		s = n
	}
	if s.conn != noConn {
		s.patience = 2 * max(silence, s.patience) // taken from a silent connection
	}
	s.take(conn, rate, now)
	p.compact()
	return s
}

// follow moves conn on to the segment after seg, when nobody works on it and nothing of it is written yet. It lets a
// response that carries more than seg (the first one carries the whole file) be read on instead of being thrown away.
func (p *rangePlan) follow(conn int, seg *segment, at, bodyEnd int64, now time.Time) *segment {
	p.mu.Lock()
	defer p.mu.Unlock()
	if seg.conn != conn || !seg.done() || at != seg.end+1 || at > bodyEnd || at >= p.total {
		return nil
	}
	next := p.segs[p.find(at)]
	if next.conn != noConn || next.start != at || next.cur != at {
		return nil
	}
	seg.conn = noConn
	next.take(conn, seg.speed, now)
	return next
}

// room returns where conn writes next in seg and how many bytes are still wanted there. Nothing is wanted when the
// segment is complete, was shortened to what is written, or went to another connection.
func (p *rangePlan) room(conn int, seg *segment) (at, n int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if seg.conn != conn {
		return seg.cur, 0
	}
	return seg.cur, max(0, seg.end+1-seg.cur)
}

// commit records n bytes conn has written at the segment's write position and returns the total written so far. Bytes
// beyond an end that moved in the meantime belong to the connection that took them over and are not counted twice.
func (p *rangePlan) commit(conn int, seg *segment, n int64, now time.Time) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if seg.conn != conn {
		return p.written
	}
	n = min(n, seg.end+1-seg.cur)
	seg.cur += n
	seg.dataAt, seg.patience = now, 2*now.Sub(seg.dataAt)
	p.written += n
	if elapsed := now.Sub(seg.sampleAt); elapsed >= speedWindow {
		seg.speed = float64(seg.cur-seg.sampleFrom) / elapsed.Seconds()
		seg.sampleAt, seg.sampleFrom = now, seg.cur
	}
	return p.written
}

// release gives up conn's segment; what is missing of it becomes free for any connection.
func (p *rangePlan) release(conn int, seg *segment) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if seg.conn != conn {
		return
	}
	seg.conn = noConn
	if !seg.done() {
		p.wake()
	}
}

func (p *rangePlan) wake() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// notify wakes the connections that wait for work.
func (p *rangePlan) notify() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wake()
}

// freed is closed when there may be new work. Take it before calling propose, so that no change is missed.
func (p *rangePlan) freed() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed
}

func (p *rangePlan) done() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.written
}

func (p *rangePlan) complete() bool { return p.done() == p.total }

// find returns the index of the segment that contains offset.
func (p *rangePlan) find(offset int64) int {
	for i, s := range p.segs {
		if offset <= s.end {
			return i
		}
	}
	return len(p.segs) - 1
}

func (p *rangePlan) insert(i int, s *segment) {
	p.segs = append(p.segs, nil)
	copy(p.segs[i+1:], p.segs[i:])
	p.segs[i] = s
}

// compact joins finished neighbours nobody works on, so a long download does not collect segments.
func (p *rangePlan) compact() {
	kept := p.segs[:0]
	for _, s := range p.segs {
		if len(kept) > 0 {
			if last := kept[len(kept)-1]; last.done() && last.conn == noConn && s.done() && s.conn == noConn {
				last.end, last.cur = s.end, s.cur
				continue
			}
		}
		kept = append(kept, s)
	}
	clear(p.segs[len(kept):])
	p.segs = kept
}

// checkpoint returns the plan as checkpoint rows and the number of bytes they cover. A finished part is joined with the
// part after it, so there is never more than one row per unfinished part (plus a finished last one): older versions
// open one connection for every unfinished row.
func (p *rangePlan) checkpoint(jobID string, at time.Time) (rows []job.HTTPCheckpointSegment, written int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.segs {
		if n := len(rows); n > 0 && rows[n-1].CurrentOffset > rows[n-1].EndOffset {
			rows[n-1].CurrentOffset, rows[n-1].EndOffset = s.cur, s.end
			continue
		}
		rows = append(rows, job.HTTPCheckpointSegment{JobID: jobID, SegmentIndex: len(rows), StartOffset: s.start, CurrentOffset: s.cur, EndOffset: s.end, UpdatedAt: at})
	}
	for i := range rows {
		rows[i].VerifiedBytes = rows[i].CurrentOffset - rows[i].StartOffset
		rows[i].Completed = rows[i].CurrentOffset > rows[i].EndOffset
	}
	return rows, p.written
}
