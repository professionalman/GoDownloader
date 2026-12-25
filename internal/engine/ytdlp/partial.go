package ytdlp

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"

	"downloader/internal/storage"
)

// seal keeps the files of a download that has ended for the next start. fragments says that yt-dlp put a file together from
// fragments.
func seal(workDir, jobID string, fragments bool) {
	if workDir == "" {
		return
	}
	err := storage.ValidateWorkDirMarker(workDir, jobID)
	if err == nil {
		err = dropDoubtfulParts(workDir, fragments)
	}
	if err == nil {
		err = storage.SealWorkDir(workDir, jobID)
	}
	if err != nil {
		log.Printf("ytdlp: job %s will start over, because its unfinished files could not be secured: %v", jobID, err)
	}
}

// dropDoubtfulParts removes unfinished files that yt-dlp would continue at the wrong place. It adds every fragment to
// name.part and then writes the number of fragments to name.ytdl; at the end it deletes name.ytdl and renames name.part. It
// can have been stopped between any two of these steps, and would then add fragments a second time without an error.
func dropDoubtfulParts(dir string, fragments bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		stem, isPart := strings.CutSuffix(entry.Name(), ".part")
		if !isPart {
			continue
		}
		part, count := filepath.Join(dir, entry.Name()), filepath.Join(dir, stem+".ytdl")
		counted, err := os.Stat(count)
		if errors.Is(err, os.ErrNotExist) {
			if !fragments {
				continue // a file that is loaded in one piece
			}
		} else if err != nil {
			return err
		} else {
			written, err := os.Stat(part)
			if err != nil {
				return err
			}
			if !written.ModTime().After(counted.ModTime()) && hasFragmentCount(count) {
				continue
			}
			if err := os.Remove(count); err != nil {
				return err
			}
		}
		if err := os.Remove(part); err != nil {
			return err
		}
	}
	return nil
}

func hasFragmentCount(path string) bool {
	data, err := os.ReadFile(path)
	var count struct {
		Downloader struct {
			Current struct {
				Index *int `json:"index"`
			} `json:"current_fragment"`
		} `json:"downloader"`
	}
	return err == nil && json.Unmarshal(data, &count) == nil && count.Downloader.Current.Index != nil
}

// hasFragments reports whether a download in dir is being put together from fragments.
func hasFragments(dir string) bool {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".ytdl") {
			return true
		}
	}
	return false
}
