package torrent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/anacrolix/torrent/metainfo"

	"downloader/internal/job"
)

// record is what the engine remembers about a torrent, in <hash>.json. The torrent itself lies next to it in
// <hash>.torrent as soon as it is known; a magnet link does not contain it.
type record struct {
	Hash     string `json:"hash"`
	JobID    string `json:"jobId"`
	Magnet   string `json:"magnet,omitempty"`
	SavePath string `json:"savePath"`

	// Names are the places of the files below SavePath, chosen once: the job remembers them too, for deleting.
	Names      []string                  `json:"names,omitempty"`
	Priorities []job.TorrentFilePriority `json:"priorities,omitempty"`
	Trackers   []string                  `json:"trackers,omitempty"` // added by the user

	Stopped bool   `json:"stopped"`
	Started bool   `json:"started"` // files or folders of this torrent can exist
	Pieces  []byte `json:"pieces,omitempty"`
	Done    bool   `json:"done,omitempty"` // every chosen file was complete

	DownloadLimit int64    `json:"downloadLimit,omitempty"`
	UploadLimit   int64    `json:"uploadLimit,omitempty"`
	RatioLimit    *float64 `json:"ratioLimit,omitempty"`
	SeedingLimit  *int64   `json:"seedingLimitSeconds,omitempty"`

	Uploaded    int64   `json:"uploaded,omitempty"`
	SeedingTime float64 `json:"seedingSeconds,omitempty"`

	Failure string `json:"failure,omitempty"`
}

func (e *Engine) recordPath(hash string) string { return filepath.Join(e.dir, hash+".json") }
func (e *Engine) infoPath(hash string) string   { return filepath.Join(e.dir, hash+".torrent") }
func (e *Engine) restPath(hash string) string   { return filepath.Join(e.dir, hash) }

// save writes the record. It needs it.mu.
func (it *item) save() error {
	if it.removed {
		return nil // somebody waited while the torrent was removed
	}
	data, err := json.Marshal(it.rec)
	if err != nil {
		return err
	}
	return writeFile(it.e.recordPath(it.rec.Hash), data)
}

// writeFile replaces a file in one step, so that a crash leaves the old or the new one.
func writeFile(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		if err = os.Rename(tmp, path); err == nil || attempt == 5 {
			return err
		}
		time.Sleep(20 * time.Millisecond) // a virus scanner can hold the file for a moment
	}
}

func (e *Engine) loadItem(path string) (*item, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	it := &item{e: e}
	if err := json.Unmarshal(data, &it.rec); err != nil {
		return nil, err
	}
	if it.rec.Hash == "" || it.rec.Hash != strings.TrimSuffix(filepath.Base(path), ".json") {
		return nil, errors.New("not the record of a torrent")
	}
	if mi, err := metainfo.LoadFromFile(e.infoPath(it.rec.Hash)); err == nil {
		if err := it.setMetainfo(mi); err != nil {
			return nil, err
		}
	} else if it.rec.Magnet == "" {
		return nil, fmt.Errorf("the torrent file is missing: %w", err)
	}
	return it, nil
}

// setMetainfo takes over the content of a .torrent file. The first time it chooses the names of the files. It needs
// it.mu or an item nobody else has yet.
func (it *item) setMetainfo(mi *metainfo.MetaInfo) error {
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return fmt.Errorf("the torrent is damaged: %w", err)
	}
	if err := check(&info); err != nil {
		return fmt.Errorf("the torrent is damaged: %w", err)
	}
	it.e.names.Lock()
	defer it.e.names.Unlock()
	files := layout(&info, func(name string) bool {
		return len(it.rec.Names) == 0 && it.e.nameTaken(it.rec.SavePath, name)
	})
	if len(files) == 0 {
		return errors.New("the torrent has no files")
	}
	if len(it.rec.Names) == 0 {
		for _, f := range files {
			it.rec.Names = append(it.rec.Names, f.rel)
			it.rec.Priorities = append(it.rec.Priorities, job.PriorityNormal)
		}
	}
	if len(it.rec.Names) != len(files) || len(it.rec.Priorities) != len(files) {
		return errors.New("the record does not belong to this torrent")
	}
	for i := range files {
		files[i].rel = it.rec.Names[i]
	}
	it.e.claimed[claim(it.rec.SavePath, it.rec.top())] = it.rec.Hash
	it.mi, it.info, it.files = mi, &info, files
	return nil
}

const (
	maxPieces  = 1 << 21 // 2 TB with pieces of 1 MB
	maxFolders = 100     // inside each other
)

// check refuses a torrent whose numbers do not fit together. It comes from strangers, and calculating with them could take
// for ever or use up the memory.
func check(info *metainfo.Info) error {
	size := info.PieceLength
	if size <= 0 || size > 1<<30 {
		return errors.New("its piece size is not valid")
	}
	if info.HasV2() && (size < 16<<10 || size&(size-1) != 0) {
		return errors.New("its piece size is not valid")
	}
	if info.HasV2() {
		if err := info.FileTree.Validate(); err != nil {
			return err
		}
	}
	var total, pieces int64
	add := func(fi metainfo.FileInfo) error {
		if fi.Length < 0 || fi.Length > 1<<50 {
			return errors.New("the size of a file is not valid")
		}
		if len(fi.BestPath()) > maxFolders {
			return errors.New("it has too many folders inside each other")
		}
		total += fi.Length
		pieces += (fi.Length + size - 1) / size
		if total > 1<<50 {
			return errors.New("its size is not valid")
		}
		return nil
	}
	for _, fi := range info.UpvertedFiles() {
		if err := add(fi); err != nil {
			return err
		}
	}
	if info.HasV1() {
		// A torrent of both versions has two lists of its files. Only the first has padding between them.
		inV2 := pieces
		total = 0
		for fi := range info.UpvertedV1Files() {
			if err := add(fi); err != nil {
				return err
			}
		}
		pieces = (total + size - 1) / size
		if int64(len(info.Pieces)) != pieces*20 || info.HasV2() && inV2 != pieces {
			return errors.New("the number of pieces does not fit its size")
		}
	}
	if int64(info.NumPieces()) != pieces {
		return errors.New("the number of pieces does not fit its size")
	}
	if pieces > maxPieces || pieces == 0 && total > 0 {
		return errors.New("it has too many pieces")
	}
	return nil
}

// nameTaken reports whether something in the destination folder, or another torrent, uses name. It needs e.names.
func (e *Engine) nameTaken(savePath, name string) bool {
	return takenIn(savePath, name) || e.claimed[claim(savePath, name)] != ""
}

func claim(savePath, name string) string {
	return strings.ToLower(filepath.Join(savePath, name))
}

// top is the file or folder of the torrent in the destination folder.
func (r *record) top() string {
	if len(r.Names) == 0 {
		return ""
	}
	top, _, _ := strings.Cut(r.Names[0], "/")
	return top
}
