package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The ways in which the test server treats a file.
const (
	kindSteady   = "steady"
	kindSlow     = "slow"
	kindCut      = "cut"      // some answers break off in the middle
	kindBusy     = "busy"     // some requests are answered with 503
	kindChanged  = "changed"  // the file becomes another one while it is downloaded
	kindNoRange  = "norange"  // no ranges, so a pause starts over
	kindNoLength = "nolength" // no ranges and no size
)

var kinds = []string{kindSteady, kindSlow, kindCut, kindBusy, kindChanged, kindNoRange, kindNoLength}

// remoteFile is one file of the test server. Its content follows from id and version, so nothing is stored.
type remoteFile struct {
	id     uint64
	kind   string
	name   string
	size   int64
	faults int // how many requests still go wrong

	mu       sync.Mutex
	version  uint64
	requests int
}

const patternSize = 64 << 10

// content reads one version of the file. Every 4 KB begins with its own number, so moved or repeated parts are noticed.
type content struct {
	pattern  []byte
	version  uint64
	size, at int64
}

func (f *remoteFile) content(version uint64) *content {
	var seed [32]byte
	binary.LittleEndian.PutUint64(seed[:], f.id)
	binary.LittleEndian.PutUint64(seed[8:], version)
	pattern := make([]byte, patternSize)
	_, _ = rand.NewChaCha8(seed).Read(pattern)
	return &content{pattern: pattern, version: version, size: f.size}
}

func (c *content) Read(p []byte) (int, error) {
	if c.at >= c.size {
		return 0, io.EOF
	}
	const block = 4 << 10
	n := 0
	for n < len(p) && c.at < c.size {
		index, in := c.at/block, int(c.at%block)
		var data [block]byte
		copy(data[:], c.pattern[index*block%patternSize:])
		binary.LittleEndian.PutUint64(data[:], uint64(index))
		size := min(len(p)-n, block-in, int(min(c.size-c.at, block)))
		copy(p[n:], data[in:in+size])
		n += size
		c.at += int64(size)
	}
	return n, nil
}

func (c *content) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += c.at
	case io.SeekEnd:
		offset += c.size
	}
	if offset < 0 {
		return 0, errors.New("negative position")
	}
	c.at = offset
	return offset, nil
}

// fileServer serves the files at /<id>/<name>.
type fileServer struct {
	mu    sync.Mutex
	files map[string]*remoteFile
}

func (s *fileServer) add(f *remoteFile) string {
	path := fmt.Sprintf("/%d/%s", f.id, f.name)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path] = f
	return path
}

func (s *fileServer) remove(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, path)
}

func (s *fileServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	f := s.files[r.URL.Path]
	s.mu.Unlock()
	if f == nil {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	f.requests++
	if f.kind == kindChanged && f.requests == 3 {
		f.version++
	}
	fault := f.faults > 0 && f.requests%2 == 0
	if fault {
		f.faults--
	}
	version := f.version
	f.mu.Unlock()

	if fault && f.kind == kindBusy {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	out := &pacedWriter{ResponseWriter: w, r: r, left: -1}
	if f.kind == kindSlow {
		out.perSecond = 2 << 20
	}
	if fault && f.kind == kindCut {
		out.left = f.size / 5
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	switch f.kind {
	case kindNoRange:
		w.Header().Set("Content-Length", fmt.Sprint(f.size))
		_, _ = io.Copy(out, f.content(version))
	case kindNoLength:
		_, _ = io.Copy(out, f.content(version))
	default:
		w.Header().Set("ETag", fmt.Sprintf(`"%d-%d"`, f.id, version))
		http.ServeContent(out, r, "", time.Time{}, f.content(version))
	}
}

// pacedWriter sends as fast as it can, or at perSecond bytes per second when that is set. When left is not negative, it
// breaks the connection after that many bytes.
type pacedWriter struct {
	http.ResponseWriter
	r         *http.Request
	perSecond int64
	left      int64
	sent      int64
	start     time.Time
}

func (p *pacedWriter) Write(b []byte) (int, error) {
	if p.start.IsZero() {
		p.start = time.Now()
	}
	if p.left >= 0 {
		if p.left < int64(len(b)) {
			panic(http.ErrAbortHandler)
		}
		p.left -= int64(len(b))
	}
	n, err := p.ResponseWriter.Write(b)
	p.sent += int64(n)
	if p.perSecond == 0 {
		return n, err
	}
	due := time.Duration(float64(p.sent) / float64(p.perSecond) * float64(time.Second))
	if wait := due - time.Since(p.start); err == nil && wait > 5*time.Millisecond {
		select {
		case <-time.After(wait):
		case <-p.r.Context().Done():
			return n, p.r.Context().Err()
		}
	}
	return n, err
}

// matches reports whether data is exactly one of the versions that the server has offered.
func (f *remoteFile) matches(open func() (io.ReadCloser, error)) error {
	f.mu.Lock()
	last := f.version
	f.mu.Unlock()
	var reasons []string
	for version := range last + 1 {
		data, err := open()
		if err != nil {
			return err
		}
		err = sameBytes(data, f.content(version))
		_ = data.Close()
		if err == nil {
			return nil
		}
		reasons = append(reasons, fmt.Sprintf("version %d: %v", version, err))
	}
	return errors.New(strings.Join(reasons, "; "))
}

func sameBytes(got, want io.Reader) error {
	a, b := make([]byte, 256<<10), make([]byte, 256<<10)
	for at := int64(0); ; {
		n, errA := io.ReadFull(got, a)
		m, errB := io.ReadFull(want, b)
		if errA != nil && errA != io.EOF && errA != io.ErrUnexpectedEOF {
			return errA
		}
		for i := range min(n, m) {
			if a[i] != b[i] {
				return fmt.Errorf("differs from byte %d on", at+int64(i))
			}
		}
		if n != m {
			return fmt.Errorf("%d bytes instead of %d in the part from byte %d", n, m, at)
		}
		if errA != nil || errB != nil {
			return nil
		}
		at += int64(n)
	}
}
