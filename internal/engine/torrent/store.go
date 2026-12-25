package torrent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"downloader/internal/osfile"
	appstorage "downloader/internal/storage"
)

var (
	errStoreClosed = errors.New("the torrent is stopped")
	errNotWritten  = errors.New("the drive did not store all data")
)

// maxOpenFiles limits the files a torrent with thousands of them keeps open at the same time.
const maxOpenFiles = 100

// store keeps the data of one torrent while it runs. A file is called "name.part" until it is complete. Pieces reach
// across the borders of files, so parts of files the user did not choose arrive as well; they go to a file outside the
// destination folder.
type store struct {
	dir       string // destination folder
	pieceSize int64
	total     int64
	files     []*storedFile // in the order of their data
	rest      *storedFile   // data of files that were not chosen, at its position in the torrent
	openFiles atomic.Int32

	mu      sync.Mutex
	have    bitmap
	changed bool // since the last checkpoint

	closed atomic.Bool
	broken atomic.Bool // written data did not reach the drive, and nobody knows which
}

type storedFile struct {
	path    string // when complete
	offset  int64  // in the data of the torrent
	length  int64
	wanted  bool
	missing int // pieces this file still needs; guarded by store.mu

	mu    sync.RWMutex // held for reading while the file is in use, for writing to open, close or rename it
	f     *os.File
	done  atomic.Bool // has its final name
	dirty atomic.Bool
}

type bitmap []byte

func newBitmap(n int) bitmap { return make(bitmap, (n+7)/8) }

func (b bitmap) has(i int) bool { return i/8 < len(b) && b[i/8]&(1<<(i%8)) != 0 }

func (b bitmap) set(i int, on bool) {
	if on {
		b[i/8] |= 1 << (i % 8)
	} else {
		b[i/8] &^= 1 << (i % 8)
	}
}

// newStore looks at what is on the drive and trusts have only as far as the files are there.
func newStore(dir, restPath string, info *metainfo.Info, files []fileEntry, wanted []bool, have bitmap) (*store, error) {
	s := &store{
		dir: dir, pieceSize: info.PieceLength, total: info.TotalLength(),
		have: newBitmap(info.NumPieces()),
		rest: &storedFile{path: restPath, length: info.TotalLength(), wanted: true},
	}
	if s.pieceSize <= 0 {
		return nil, errors.New("the torrent is damaged: it has no piece size")
	}
	copy(s.have, have)
	for i, fe := range files {
		s.files = append(s.files, &storedFile{
			path: filepath.Join(dir, filepath.FromSlash(fe.rel)), offset: fe.offset, length: fe.length, wanted: wanted[i],
		})
	}
	sort.SliceStable(s.files, func(a, b int) bool {
		x, y := s.files[a], s.files[b]
		return x.offset < y.offset || (x.offset == y.offset && x.length < y.length)
	})
	for _, f := range s.files {
		s.total = max(s.total, f.offset+f.length) // files can start at the beginning of a piece, with a gap before them
	}
	if err := s.compareWithDrive(); err != nil {
		return nil, err
	}
	for _, f := range s.files {
		first, end := s.pieces(f)
		for p := first; p < end; p++ {
			if !s.have.has(p) {
				f.missing++
			}
		}
	}
	return s, nil
}

// pieces returns the pieces that contain data of f.
func (s *store) pieces(f *storedFile) (first, end int) {
	if f.length == 0 {
		return 0, 0
	}
	return int(f.offset / s.pieceSize), int((f.offset + f.length + s.pieceSize - 1) / s.pieceSize)
}

// compareWithDrive forgets the pieces of files that are not there any more, and gives a finished file that lost pieces
// its temporary name back.
func (s *store) compareWithDrive() error {
	forget := func(f *storedFile, size int64) {
		first, end := s.pieces(f)
		for p := first; p < end; p++ {
			if s.have.has(p) && min(int64(p+1)*s.pieceSize, f.offset+f.length)-f.offset > size {
				s.have.set(p, false)
				s.changed = true
			}
		}
	}
	restSize, err := sizeOf(s.rest.path + partSuffix)
	if err != nil {
		return err
	}
	for _, f := range s.files {
		if !f.wanted {
			first, end := s.pieces(f)
			for p := first; p < end; p++ {
				if s.have.has(p) && min(int64(p+1)*s.pieceSize, f.offset+f.length) > restSize {
					s.have.set(p, false)
					s.changed = true
				}
			}
			continue
		}
		part, err := sizeOf(f.path + partSuffix)
		if err != nil {
			return err
		}
		whole, err := sizeOf(f.path)
		if err != nil {
			return err
		}
		if part >= 0 {
			forget(f, part)
		} else if whole == f.length {
			f.done.Store(true)
		} else if whole > 0 { // the finished file could not get its name later
			return errChanged(f.path)
		} else {
			forget(f, -1)
		}
	}
	// A piece can be lost because of the next file it reaches into.
	for _, f := range s.files {
		if !f.done.Load() || f.length == 0 {
			continue
		}
		first, end := s.pieces(f)
		for p := first; p < end; p++ {
			if !s.have.has(p) {
				if err := os.Rename(f.path, f.path+partSuffix); err != nil {
					return fmt.Errorf("the file %s cannot be changed: %w", filepath.Base(f.path), err)
				}
				f.done.Store(false)
				break
			}
		}
	}
	return nil
}

func errChanged(path string) error {
	return fmt.Errorf("the file %s was changed after the download. Move or rename it to download it again", filepath.Base(path))
}

// sizeOf returns -1 when there is no file. An error means that nobody knows.
func sizeOf(path string) (int64, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return -1, nil
	} else if err != nil {
		return -1, fmt.Errorf("the file %s cannot be read: %w", filepath.Base(path), err)
	}
	if !fi.Mode().IsRegular() {
		return -1, nil
	}
	return fi.Size(), nil
}

// use calls do with the open file.
func (s *store) use(f *storedFile, write bool, do func(*os.File) error) error {
	for {
		f.mu.RLock()
		if f.f != nil {
			defer f.mu.RUnlock()
			if write && f.done.Load() {
				return fmt.Errorf("the finished file %s was changed", filepath.Base(f.path))
			}
			return do(f.f)
		}
		f.mu.RUnlock()
		if err := s.open(f, write); err != nil {
			return err
		}
	}
}

func (s *store) open(f *storedFile, write bool) error {
	if s.openFiles.Load() >= maxOpenFiles {
		s.closeIdle(f)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.f != nil {
		return nil
	}
	if s.closed.Load() {
		return errStoreClosed
	}
	var err error
	if f.done.Load() {
		f.f, err = os.Open(f.path)
	} else {
		if write {
			if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
				return err
			}
			if f.f, err = os.OpenFile(f.path+partSuffix, os.O_RDWR|os.O_CREATE, 0o644); err == nil {
				if fi, statErr := f.f.Stat(); statErr == nil && fi.Size() == 0 {
					_ = osfile.MarkSparse(f.f) // some drives cannot; the download is only slower then
				}
			}
		} else {
			f.f, err = os.OpenFile(f.path+partSuffix, os.O_RDWR, 0)
		}
	}
	if err != nil {
		f.f = nil
		return err
	}
	s.openFiles.Add(1)
	return nil
}

// closeIdle closes the files nobody reads or writes at the moment.
func (s *store) closeIdle(except *storedFile) {
	for _, f := range s.files {
		if f != except && f.mu.TryLock() {
			_ = s.closeFile(f)
			f.mu.Unlock()
		}
	}
}

// closeFile needs f.mu.
func (s *store) closeFile(f *storedFile) error {
	if f.f == nil {
		return nil
	}
	var err error
	if f.dirty.Swap(false) {
		err = f.f.Sync()
	}
	err = errors.Join(err, f.f.Close())
	if err != nil {
		s.broken.Store(true)
	}
	f.f = nil
	s.openFiles.Add(-1)
	return err
}

// span calls do for every file, chosen or not, that has data in b, which lies at off in the torrent.
func (s *store) span(b []byte, off int64, do func(f *storedFile, b []byte, off int64) error) error {
	end := off + int64(len(b))
	i := sort.Search(len(s.files), func(i int) bool { return s.files[i].offset+s.files[i].length > off })
	for ; i < len(s.files) && s.files[i].offset < end; i++ {
		f := s.files[i]
		if f.length == 0 {
			continue
		}
		from, to := max(off, f.offset), min(end, f.offset+f.length)
		target, at := f, from-f.offset
		if !f.wanted {
			target, at = s.rest, from
		}
		if err := do(target, b[from-off:to-off], at); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) readAt(b []byte, off int64) (int, error) {
	if off < 0 || off >= s.total {
		return 0, io.EOF
	}
	short := int64(len(b)) > s.total-off
	if short {
		b = b[:s.total-off]
	}
	clear(b) // padding between files is zero
	err := s.span(b, off, func(f *storedFile, b []byte, off int64) error {
		return s.use(f, false, func(file *os.File) error {
			_, err := file.ReadAt(b, off)
			return err
		})
	})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = io.ErrUnexpectedEOF
		}
		return 0, err
	}
	if short {
		return len(b), io.EOF
	}
	return len(b), nil
}

func (s *store) writeAt(b []byte, off int64) (int, error) {
	err := s.span(b, off, func(f *storedFile, b []byte, off int64) error {
		return s.use(f, true, func(file *os.File) error {
			_, err := file.WriteAt(b, off)
			f.dirty.Store(true)
			return err
		})
	})
	if err != nil {
		return 0, err
	}
	return len(b), nil
}

func (s *store) mark(piece int, complete bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return errStoreClosed
	}
	if s.have.has(piece) == complete {
		return nil
	}
	s.have.set(piece, complete)
	s.changed = true
	from := int64(piece) * s.pieceSize
	i := sort.Search(len(s.files), func(i int) bool { return s.files[i].offset+s.files[i].length > from })
	for ; i < len(s.files) && s.files[i].offset < from+s.pieceSize; i++ {
		if f := s.files[i]; f.length > 0 && complete {
			f.missing--
		} else if f.length > 0 {
			f.missing++
		}
	}
	return nil
}

func (s *store) has(piece int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.have.has(piece)
}

// checkpoint returns the pieces that are safely on the drive, also after a power cut.
func (s *store) checkpoint() (bitmap, error) {
	s.mu.Lock()
	have := append(bitmap(nil), s.have...)
	s.changed = false
	s.mu.Unlock()
	var errs []error
	for _, f := range append([]*storedFile{s.rest}, s.files...) {
		f.mu.RLock() // also waits for closeIdle, which may be flushing it
		if f.f != nil && f.dirty.Swap(false) {
			if err := f.f.Sync(); err != nil {
				s.broken.Store(true)
				errs = append(errs, err)
			}
		}
		f.mu.RUnlock()
	}
	if s.broken.Load() {
		return nil, errors.Join(append(errs, errNotWritten)...)
	}
	return have, nil
}

// complete returns the chosen files that have all their data but not their final name.
func (s *store) complete() []*storedFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ready []*storedFile
	for _, f := range s.files {
		if f.wanted && f.missing == 0 && !f.done.Load() {
			ready = append(ready, f)
		}
	}
	return ready
}

// finish gives a complete file its final name. Its pieces have to be in a checkpoint before.
func (s *store) finish(f *storedFile) error {
	if f.length == 0 {
		if err := s.open(f, true); err != nil { // nothing was ever written to it
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := s.closeFile(f); err != nil {
		return err
	}
	part := f.path + partSuffix
	if err := osfile.ClearSparse(part); err != nil {
		return err
	}
	// The empty file reserves the name, so that a file somebody else puts there at this moment is not overwritten. One
	// can be left from a crash at this point.
	switch size, _ := sizeOf(f.path); {
	case size == 0 && f.length > 0:
	default:
		reserved, err := os.OpenFile(f.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_ = reserved.Close()
	}
	if err := os.Rename(part, f.path); err != nil {
		_ = os.Remove(f.path)
		return err
	}
	f.done.Store(true)
	_ = appstorage.MarkFromWeb(f.path, "") // some drives cannot store the mark
	return nil
}

// finished reports whether every chosen file is complete and has its final name.
func (s *store) finished() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.files {
		if f.wanted && (f.missing > 0 || !f.done.Load()) {
			return false
		}
	}
	return true
}

func (s *store) hasChanged() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// close flushes and closes the files. It returns what is safely on the drive.
func (s *store) close() (bitmap, error) {
	s.closed.Store(true)
	var errs []error
	for _, f := range append([]*storedFile{s.rest}, s.files...) {
		f.mu.Lock()
		errs = append(errs, s.closeFile(f))
		f.mu.Unlock()
	}
	if s.broken.Load() {
		errs = append(errs, errNotWritten)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.have, errors.Join(errs...)
}

// removeUnfinished deletes the parts of incomplete files and the folders that are empty then.
func removeUnfinished(dir string, files []fileEntry, alsoFinished bool) error {
	var errs []error
	remove := func(path string) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	dirs := map[string]bool{}
	for _, fe := range files {
		path := filepath.Join(dir, filepath.FromSlash(fe.rel))
		remove(path + partSuffix)
		if alsoFinished {
			remove(path)
		}
		for d := filepath.Dir(path); len(d) > len(dir) && !dirs[d]; d = filepath.Dir(d) {
			dirs[d] = true
		}
	}
	sorted := make([]string, 0, len(dirs))
	for d := range dirs {
		sorted = append(sorted, d)
	}
	sort.Slice(sorted, func(a, b int) bool {
		return strings.Count(sorted[a], string(filepath.Separator)) > strings.Count(sorted[b], string(filepath.Separator))
	})
	for _, d := range sorted {
		_ = os.Remove(d) // fails when something is left in it
	}
	return errors.Join(errs...)
}

// OpenTorrent and the pieces below are what the library sees of the store.
func (s *store) OpenTorrent(context.Context, *metainfo.Info, metainfo.Hash) (storage.TorrentImpl, error) {
	return storage.TorrentImpl{
		Piece: func(p metainfo.Piece) storage.PieceImpl { return piece{s, p.Index(), p.Offset()} },
		Close: func() error { return nil },
	}, nil
}

type piece struct {
	s      *store
	index  int
	offset int64
}

func (p piece) ReadAt(b []byte, off int64) (int, error)  { return p.s.readAt(b, p.offset+off) }
func (p piece) WriteAt(b []byte, off int64) (int, error) { return p.s.writeAt(b, p.offset+off) }
func (p piece) MarkComplete() error                      { return p.s.mark(p.index, true) }
func (p piece) MarkNotComplete() error                   { return p.s.mark(p.index, false) }
func (p piece) Completion() storage.Completion {
	return storage.Completion{Ok: true, Complete: p.s.has(p.index)}
}

// nothing is the storage while only the list of files of a magnet link is looked up.
type nothing struct{}

func (nothing) OpenTorrent(context.Context, *metainfo.Info, metainfo.Hash) (storage.TorrentImpl, error) {
	return storage.TorrentImpl{
		Piece: func(metainfo.Piece) storage.PieceImpl { return nothing{} },
		Close: func() error { return nil },
	}, nil
}

func (nothing) ReadAt([]byte, int64) (int, error)  { return 0, io.EOF }
func (nothing) WriteAt([]byte, int64) (int, error) { return 0, errStoreClosed }
func (nothing) MarkComplete() error                { return errStoreClosed }
func (nothing) MarkNotComplete() error             { return nil }
func (nothing) Completion() storage.Completion     { return storage.Completion{Ok: true} }
