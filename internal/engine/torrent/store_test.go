package torrent

import (
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
)

func free(string) bool { return false }

func multi(name string, files ...metainfo.FileInfo) *metainfo.Info {
	info := &metainfo.Info{Name: name, PieceLength: 16, Files: files}
	info.Pieces = make([]byte, 20*((info.TotalLength()+15)/16))
	return info
}

func file(length int64, path ...string) metainfo.FileInfo {
	return metainfo.FileInfo{Length: length, Path: path}
}

// The names in a torrent come from strangers. None may lead out of the folder, and all must be possible on Windows.
func TestNamesStayInTheFolder(t *testing.T) {
	pad := file(3, ".pad", "3")
	pad.Attr = "p"
	info := multi(`..`,
		file(1, "..", "..", "evil.exe"), file(1, `C:\Windows\x.dll`), file(1, "a/../../b"), file(1, "CON"),
		file(1, "Name.txt"), file(1, "name.TXT"), file(1, "a?"), file(1, "a*"), file(1, "movie.mkv"),
		file(1, "movie.mkv.part"), file(1, "Dir", "x"), file(1, "dir", "x"), file(1, "end. "), pad, file(1, ""),
	)
	files := layout(info, free)
	if len(files) != 14 {
		t.Fatalf("%d files, padding must be left out", len(files))
	}
	root := t.TempDir()
	seen := map[string]bool{}
	for _, f := range files {
		full := filepath.Join(root, filepath.FromSlash(f.rel))
		if rel, err := filepath.Rel(root, full); err != nil || strings.HasPrefix(rel, "..") || !filepath.IsLocal(filepath.FromSlash(f.rel)) {
			t.Errorf("%q leads out of the folder", f.rel)
		}
		if strings.ContainsAny(f.rel, `<>:"\|?*`) {
			t.Errorf("%q has characters Windows refuses", f.rel)
		}
		key := strings.ToLower(f.rel)
		if seen[key] || seen[key+partSuffix] || seen[strings.TrimSuffix(key, partSuffix)] {
			t.Errorf("%q is used twice", f.rel)
		}
		seen[key] = true
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0o644); err != nil {
			t.Errorf("%q cannot be created: %v", f.rel, err)
		}
	}
	if files[12].offset != 12 || files[13].offset != 16 {
		t.Errorf("the data behind the padding is at %d", files[13].offset)
	}
}

func TestNameThatIsTaken(t *testing.T) {
	taken := func(name string) bool { return name == "Film.mkv" || name == "Film (1).mkv" || name == "Season 1.5 HD" }
	one := &metainfo.Info{Name: "Film.mkv", Length: 5, PieceLength: 16}
	if f := layout(one, taken); f[0].rel != "Film (2).mkv" || f[0].length != 5 {
		t.Errorf("got %+v", f)
	}
	if f := layout(multi("Season 1.5 HD", file(1, "a")), taken); f[0].rel != "Season 1.5 HD (1)/a" {
		t.Errorf("got %+v", f)
	}
}

// writePieces stores data piece by piece in a random order, as peers deliver it.
func writePieces(t *testing.T, s *store, data []byte, pieces ...int) {
	t.Helper()
	if pieces == nil {
		pieces = rand.Perm((len(data) + 15) / 16)
	}
	for _, p := range pieces {
		from, to := p*16, min(len(data), p*16+16)
		if _, err := s.writeAt(data[from:to], int64(from)); err != nil {
			t.Fatal(err)
		}
		if err := s.mark(p, true); err != nil {
			t.Fatal(err)
		}
	}
}

func finishAll(t *testing.T, s *store) {
	t.Helper()
	if _, err := s.checkpoint(); err != nil {
		t.Fatal(err)
	}
	for _, f := range s.complete() {
		if err := s.finish(f); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStore(t *testing.T) {
	data := make([]byte, 100)
	rand.Read(data)
	info := multi("T", file(20, "a"), file(0, "empty"), file(30, "skipped"), file(50, "sub", "b"))
	files := layout(info, free)
	wanted := []bool{true, true, false, true}
	dir, rest := t.TempDir(), filepath.Join(t.TempDir(), "hash")
	open := func(have bitmap) *store {
		t.Helper()
		s, err := newStore(dir, rest, info, files, wanted, have)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	path := func(rel string) string { return filepath.Join(dir, "T", rel) }

	s := open(nil)
	writePieces(t, s, data, 0, 6, 3)
	if s.finished() || len(s.complete()) != 1 { // only the empty file
		t.Fatalf("complete: %d", len(s.complete()))
	}
	if _, err := os.Stat(path("a")); err == nil {
		t.Fatal("an incomplete file has its final name")
	}
	have, err := s.close()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.mark(1, true); err == nil {
		t.Fatal("a closed store accepted a piece")
	}

	s = open(have)
	if !s.has(0) || !s.has(3) || s.has(1) {
		t.Fatal("the progress was lost")
	}
	writePieces(t, s, data)
	finishAll(t, s)
	if !s.finished() {
		t.Fatal("not finished")
	}
	for rel, want := range map[string][]byte{"a": data[:20], "empty": {}, "sub/b": data[50:]} {
		if got, err := os.ReadFile(path(rel)); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s is wrong: %v", rel, err)
		}
	}
	if _, err := os.Stat(path("skipped")); err == nil {
		t.Error("a file the user did not choose is in the folder")
	}
	all := make([]byte, 120)
	if n, _ := s.readAt(all, 0); n != 100 || !bytes.Equal(all[:n], data) {
		t.Error("the data for other people is wrong")
	}
	have, _ = s.close()

	// The user deletes one finished file and changes nothing else.
	if err := os.Remove(path("a")); err != nil {
		t.Fatal(err)
	}
	s = open(have)
	if s.has(0) || s.has(1) || !s.has(2) || !s.has(6) {
		t.Errorf("wrong pieces are trusted: %b", s.have)
	}
	writePieces(t, s, data, 0, 1)
	finishAll(t, s)
	if got, _ := os.ReadFile(path("a")); !bytes.Equal(got, data[:20]) || !s.finished() {
		t.Error("the deleted file did not come back")
	}
	_, _ = s.close()

	if err := removeUnfinished(dir, files, true); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// Between the checkpoint and the new name of a file the PC can stop.
func TestCrashWhileAFileGetsItsName(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 2)
	info := &metainfo.Info{Name: "f.bin", Length: 32, PieceLength: 16, Pieces: make([]byte, 40)}
	files, dir := layout(info, free), t.TempDir()
	s, err := newStore(dir, filepath.Join(t.TempDir(), "h"), info, files, []bool{true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writePieces(t, s, data)
	have, _ := s.close()
	final := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(final, nil, 0o644); err != nil { // the reserved name
		t.Fatal(err)
	}
	s, err = newStore(dir, filepath.Join(t.TempDir(), "h"), info, files, []bool{true}, have)
	if err != nil {
		t.Fatal(err)
	}
	if s.finished() {
		t.Fatal("the empty file counts as finished")
	}
	finishAll(t, s)
	if got, _ := os.ReadFile(final); !bytes.Equal(got, data) {
		t.Fatalf("got %q", got)
	}
	_, _ = s.close()
}

// A file somebody put there meanwhile is not overwritten.
func TestForeignFileIsKept(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 16)
	info := &metainfo.Info{Name: "f.bin", Length: 16, PieceLength: 16, Pieces: make([]byte, 20)}
	dir := t.TempDir()
	s, err := newStore(dir, filepath.Join(t.TempDir(), "h"), info, layout(info, free), []bool{true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writePieces(t, s, data)
	final := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(final, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.finish(s.complete()[0]); err == nil {
		t.Error("no error")
	}
	if got, _ := os.ReadFile(final); string(got) != "mine" {
		t.Errorf("the file of the user is gone: %q", got)
	}
	_, _ = s.close()
}

func TestManyFilesStayWithinTheLimit(t *testing.T) {
	var list []metainfo.FileInfo
	for i := range 3 * maxOpenFiles {
		list = append(list, file(16, "f"+strings.Repeat("i", i%7)+string(rune('a'+i%26)), "x"))
	}
	info := multi("many", list...)
	data := make([]byte, info.TotalLength())
	rand.Read(data)
	files := layout(info, free)
	wanted := make([]bool, len(files))
	for i := range wanted {
		wanted[i] = true
	}
	s, err := newStore(t.TempDir(), filepath.Join(t.TempDir(), "h"), info, files, wanted, nil)
	if err != nil {
		t.Fatal(err)
	}
	writePieces(t, s, data)
	if n := s.openFiles.Load(); n > maxOpenFiles+1 {
		t.Errorf("%d files are open", n)
	}
	finishAll(t, s)
	got := make([]byte, len(data))
	if _, err := s.readAt(got, 0); err != nil || !bytes.Equal(got, data) {
		t.Errorf("the data is wrong: %v", err)
	}
	if _, err := s.close(); err != nil || s.openFiles.Load() != 0 {
		t.Errorf("%d files are still open, %v", s.openFiles.Load(), err)
	}
}
