package torrent

import (
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/anacrolix/torrent/metainfo"

	"downloader/internal/filename"
)

// partSuffix ends the name of a file as long as it is not complete.
const partSuffix = ".part"

// fileEntry is one file of a torrent and the place it gets in the destination folder.
type fileEntry struct {
	index  int    // position in the library's list of files, which includes padding
	rel    string // below the destination folder, with "/" as separator
	offset int64  // position in the data of the torrent
	length int64
}

// layout gives every file of a torrent a name that Windows accepts, that stays inside the destination folder and that no
// other file has, neither of this torrent nor, according to taken, of anything else in the folder. The names inside a
// torrent come from strangers. Padding files, which only fill up pieces, are left out.
func layout(info *metainfo.Info, taken func(name string) bool) []fileEntry {
	if !info.IsDir() {
		name := filename.Safe(info.BestName())
		if name == "" {
			name = "torrent"
		}
		return []fileEntry{{rel: unique(name, taken), length: info.TotalLength()}}
	}

	top := filename.SafeFolder(info.BestName())
	if top == "" {
		top = "torrent"
	}
	top = unique(top, taken)
	names := newNameSet()
	var files []fileEntry
	for i, fi := range info.UpvertedFiles() {
		if isPadding(fi) {
			continue
		}
		files = append(files, fileEntry{
			index: i, rel: top + "/" + names.place(fi.BestPath()), offset: fi.TorrentOffset, length: fi.Length,
		})
	}
	return files
}

func isPadding(fi metainfo.FileInfo) bool {
	if strings.Contains(fi.Attr, "p") {
		return true
	}
	p := fi.BestPath()
	return len(p) == 2 && p[0] == ".pad"
}

// unique adds a number to name until it is free.
func unique(name string, taken func(string) bool) string {
	name, _ = uniqueFrom(name, 1, taken)
	return name
}

// uniqueFrom is unique with the first number to try. It returns the next one.
func uniqueFrom(name string, n int, taken func(string) bool) (string, int) {
	ext := path.Ext(name)
	if len(ext) > 10 || strings.ContainsRune(ext, ' ') {
		ext = "" // not an extension but the end of a name with a dot in it
	}
	base := strings.TrimSuffix(name, ext)
	for ; taken(name); n++ {
		name = base + " (" + strconv.Itoa(n) + ")" + ext
	}
	return name, n
}

// nameSet hands out the names inside the folder of a torrent. Windows does not tell apart upper and lower case, and
// different names can become the same one when forbidden characters are replaced.
type nameSet struct {
	files map[string]bool
	dirs  map[string]string // folder in the torrent -> folder on the drive
	used  map[string]bool   // folders on the drive
	next  map[string]int    // number to try next for a name: a torrent can have the same one very often
}

func newNameSet() *nameSet {
	return &nameSet{files: map[string]bool{}, dirs: map[string]string{"": ""}, used: map[string]bool{}, next: map[string]int{}}
}

func (s *nameSet) unique(dir, name string, taken func(string) bool) string {
	key := strings.ToLower(path.Join(dir, name))
	free, next := uniqueFrom(name, max(1, s.next[key]), taken)
	if next > 1 {
		s.next[key] = next
	}
	return free
}

func (s *nameSet) place(elements []string) string {
	if len(elements) == 0 {
		elements = []string{"file"}
	}
	last := len(elements) - 1
	dir := s.dir(elements[:last])
	name := filename.Safe(strings.ReplaceAll(elements[last], "/", "_"))
	if name == "" {
		name = "file"
	}
	name = s.unique(dir, name, func(name string) bool {
		key := strings.ToLower(path.Join(dir, name))
		return s.files[key] || s.used[key] || s.files[key+partSuffix] || s.files[strings.TrimSuffix(key, partSuffix)]
	})
	full := path.Join(dir, name)
	s.files[strings.ToLower(full)] = true
	return full
}

func (s *nameSet) dir(elements []string) string {
	key := strings.Join(elements, "\x00")
	if dir, ok := s.dirs[key]; ok {
		return dir
	}
	parent := s.dir(elements[:len(elements)-1])
	name := filename.SafeFolder(elements[len(elements)-1])
	if name == "" {
		name = "folder"
	}
	name = s.unique(parent, name, func(name string) bool {
		key := strings.ToLower(path.Join(parent, name))
		return s.files[key] || s.used[key]
	})
	dir := path.Join(parent, name)
	s.dirs[key], s.used[strings.ToLower(dir)] = dir, true
	return dir
}

// takenIn reports whether a name is in use in dir, also as the name of an unfinished file.
func takenIn(dir, name string) bool {
	for _, n := range []string{name, name + partSuffix} {
		if _, err := os.Lstat(filepath.Join(dir, n)); err == nil {
			return true
		}
	}
	return false
}
