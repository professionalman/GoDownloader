package ytdlp

import (
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"downloader/internal/job"
	"downloader/internal/storage"
)

// yt-dlp loads many videos in fragments: each one into name.part-FragN, which it then adds to name.part. The number of
// added fragments is in name.ytdl. Continuing with name.part damages some videos: yt-dlp may have been stopped before it
// counted a fragment, and with HLS it adds the header again and then leaves out a fragment. So it keeps the fragments
// (--keep-fragments), and a continued download puts name.part together again from those that are there.
var fragmentRe = regexp.MustCompile(`^(.+)\.part-Frag\d+(\.part)?$`)

// keptBytes is the size of the fragments in dir that a continued download uses again.
func keptBytes(dir string) int64 {
	entries, _ := os.ReadDir(dir)
	var size int64
	for _, entry := range entries {
		if fragmentRe.MatchString(entry.Name()) {
			if info, err := entry.Info(); err == nil {
				size += info.Size()
			}
		}
	}
	return size
}

// addKept corrects the progress of a continued file. yt-dlp counts the kept fragments, but not their bytes, and its
// percentage and total come out wrong. Call it with s.mu held.
func (s *downloadState) addKept(p *progressInfo) {
	if s.kept == 0 {
		return
	}
	if p.Fragments == 0 {
		if s.keptSeen && p.Percent >= 100 {
			s.kept = 0 // the file is complete, and nothing of the next one was there
		}
		return
	}
	s.keptSeen = true
	done := min(float64(p.Fragment)/float64(p.Fragments), 1)
	p.Percent = 100 * done
	p.DownloadedBytes += s.kept
	p.TotalBytes, p.ETASeconds = 0, 0
	if done > 0 {
		p.TotalBytes = int64(float64(p.DownloadedBytes) / done)
		if p.Speed > 0 {
			p.ETASeconds = (p.TotalBytes - p.DownloadedBytes) / p.Speed
		}
	}
}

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

// crashWait is how long the programs of a crashed GoDownloader may take to end.
const crashWait = 10 * time.Second

// sealAfterCrash makes the files usable that yt-dlp was writing when GoDownloader crashed, if they are intact. Otherwise it
// leaves the folder as it is, and the download starts over.
func sealAfterCrash(j *job.Job) {
	if !storage.WorkDirInterrupted(j.WorkDir, j.ID) {
		return
	}
	err := storage.WaitForWorkDir(j.WorkDir, j.ID, crashWait)
	if err == nil {
		err = dropConverted(j)
	}
	if err != nil {
		log.Printf("ytdlp: job %s starts over after a crash of GoDownloader: %v", j.ID, err)
		return
	}
	log.Printf("ytdlp: job %s was interrupted by a crash of GoDownloader; its files are used again", j.ID)
	seal(j.WorkDir, j.ID)
}

// dropConverted removes every file that FFmpeg may have written. When GoDownloader crashes, Windows ends FFmpeg with the exit
// code 0, which means success: yt-dlp could have taken an unfinished file for the joined video. The picture and the sound are
// joined again. When they are gone already, or the video is in one file, it is loaded again.
func dropConverted(j *job.Job) error {
	entries, err := os.ReadDir(j.WorkDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".godownloader-") || fragmentRe.MatchString(name) ||
			strings.HasSuffix(name, ".part") || strings.HasSuffix(name, ".ytdl") || isStream(j, name) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(j.WorkDir, name)); err != nil {
			return err
		}
	}
	return nil
}

// isStream reports whether name is a complete file of only the picture or the sound: yt-dlp calls it name.f<format>.ext.
func isStream(j *job.Job, name string) bool {
	if j.MediaInfo == nil {
		return false
	}
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	return slices.ContainsFunc(j.MediaInfo.Formats, func(f job.MediaFormat) bool {
		return f.FormatID != "" && strings.HasSuffix(stem, ".f"+f.FormatID)
	})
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
