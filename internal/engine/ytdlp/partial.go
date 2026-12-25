package ytdlp

import (
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"downloader/internal/storage"
)

// yt-dlp loads many videos in fragments: each one into name.part-FragN, which it then adds to name.part. The number of
// added fragments is in name.ytdl. Continuing with name.part damages some videos: yt-dlp may have been stopped before it
// counted a fragment, and with HLS it adds the header again and then leaves out a fragment. So it keeps the fragments
// (--keep-fragments), and a continued download puts name.part together again from those that are there.
var fragmentRe = regexp.MustCompile(`^(.+)\.part-Frag\d+(\.part)?$`)

// seal keeps the files of a download that has ended for the next start.
func seal(workDir, jobID string) {
	if workDir == "" {
		return
	}
	err := storage.ValidateWorkDirMarker(workDir, jobID)
	if err == nil {
		err = keepWholeFragments(workDir)
	}
	if err == nil {
		err = storage.SealWorkDir(workDir, jobID)
	}
	if err != nil {
		log.Printf("ytdlp: job %s will start over, because its unfinished files could not be secured: %v", jobID, err)
	}
}

// keepWholeFragments removes what must not be continued: files that were being put together, and unfinished fragments. A
// file that is loaded in one piece stays.
func keepWholeFragments(dir string) error {
	_ = dropUsedFragments(dir) // left over ones do no harm
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	drop := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if m := fragmentRe.FindStringSubmatch(name); m != nil {
			drop[m[1]+".part"] = true
			if m[2] != "" {
				drop[name] = true
			}
		} else if stem, ok := strings.CutSuffix(name, ".ytdl"); ok {
			drop[stem+".part"], drop[name] = true, true
		}
	}
	for _, entry := range entries {
		if drop[entry.Name()] {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// dropUsedFragments removes the fragments of files that are complete. They would only take up space.
func dropUsedFragments(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	there := map[string]bool{}
	for _, entry := range entries {
		there[entry.Name()] = true
	}
	for name := range there {
		if m := fragmentRe.FindStringSubmatch(name); m != nil && there[m[1]] && !there[m[1]+".part"] {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}
