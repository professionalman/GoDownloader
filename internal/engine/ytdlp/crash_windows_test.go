package ytdlp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"downloader/internal/job"
	"downloader/internal/storage"
)

// crashDuring starts the video in another process and kills that process without warning once ready reports true. Only Windows
// ends yt-dlp then, as after a crash of GoDownloader.
func crashDuring(t *testing.T, bin string, j *job.Job, ready func() bool) {
	t.Helper()
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperGoDownloader$")
	cmd.Env = append(os.Environ(), "CRASH_YTDLP="+bin, "CRASH_JOB="+string(data))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(60 * time.Second); !ready(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("the video did not get far enough")
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
}

func TestHelperGoDownloader(t *testing.T) {
	bin := os.Getenv("CRASH_YTDLP")
	if bin == "" {
		t.Skip("only runs as another process")
	}
	var j job.Job
	if err := json.Unmarshal([]byte(os.Getenv("CRASH_JOB")), &j); err != nil {
		t.Fatal(err)
	}
	if err := NewEngine(bin, "").Resume(context.Background(), &j); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute) // until it is killed
}

func usePath(j *job.Job) string { return filepath.Join(j.WorkDir, ".godownloader-open") }

func bytesIn(j *job.Job, pattern string) (size int64) {
	names, _ := filepath.Glob(filepath.Join(j.WorkDir, pattern))
	for _, name := range names {
		if info, err := os.Stat(name); err == nil {
			size += info.Size()
		}
	}
	return size
}

// After a crash of GoDownloader alone the files are complete: Windows writes what it was given. After a power cut, which
// means another session of Windows, nobody knows, and the video starts over.
func TestVideoAfterACrash(t *testing.T) {
	for name, tt := range map[string]struct {
		change    func(note string) string
		live      bool
		continues bool
	}{
		"same session":    {continues: true},
		"other session":   {change: func(note string) string { return strings.Replace(note, "-", "9-", 1) }},
		"unknown session": {change: func(string) string { return "" }},
		"live stream":     {live: true},
	} {
		for _, pattern := range []string{"*.part", "*.part-Frag*"} {
			t.Run(name+" "+pattern, func(t *testing.T) {
				ctx := context.Background()
				bin, j, starts := pauseSetup(t)
				j.MediaInfo = &job.MediaInfo{IsLive: tt.live}
				if pattern != "*.part" {
					t.Setenv("FAKE_YTDLP_FRAGMENTS", "1")
				}
				crashDuring(t, bin, j, func() bool { return bytesIn(j, pattern) >= 100 })
				if storage.WorkDirSealed(j.WorkDir, j.ID) {
					t.Fatal("that was no crash")
				}
				if storage.WorkDirInterrupted(j.WorkDir, j.ID) == tt.live {
					t.Fatalf("live %v, but the files could be used: %v", tt.live, !tt.live)
				}
				if tt.change != nil {
					note, err := os.ReadFile(usePath(j))
					if err == nil {
						err = os.WriteFile(usePath(j), []byte(tt.change(string(note))), 0o644)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				e := NewEngine(bin, "")
				if err := e.Resume(ctx, j); err != nil {
					t.Fatal(err)
				}
				checkVideo(t, waitFor(t, e, j, "end", completed))
				if s := starts(); len(s) != 2 || (s[1] != "0") != tt.continues {
					t.Errorf("starts with %q chunks", s)
				}
				if err := e.waitUntilEnded(j.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(usePath(j)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the note is still there: %v", err)
				}
			})
		}
	}
}

// The second crash comes while the video is being continued after the first one.
func TestVideoAfterTwoCrashes(t *testing.T) {
	ctx := context.Background()
	bin, j, starts := pauseSetup(t)
	for _, size := range []int64{50, 150} {
		crashDuring(t, bin, j, func() bool { return bytesIn(j, "*.part") >= size })
	}
	e := NewEngine(bin, "")
	if err := e.Resume(ctx, j); err != nil {
		t.Fatal(err)
	}
	checkVideo(t, waitFor(t, e, j, "end", completed))
	if s := starts(); len(s) != 3 || s[0] != "0" || s[1] == "0" || s[2] == "0" {
		t.Errorf("starts with %q chunks", s)
	}
}

// GoDownloader crashes while FFmpeg joins picture and sound. Both are still there, and what FFmpeg wrote is not used.
func TestCrashWhilePictureAndSoundAreJoined(t *testing.T) {
	bin, j, _ := pauseSetup(t)
	t.Setenv("FAKE_YTDLP_CHUNKS", "3")
	t.Setenv("FAKE_YTDLP_JOIN", "1")
	j.MediaInfo = &job.MediaInfo{SelectedFmt: "137", Formats: []job.MediaFormat{{FormatID: "137"}, {FormatID: "140"}}}
	crashDuring(t, bin, j, func() bool { return bytesIn(j, "video.temp.mp4") > 0 })
	sealAfterCrash(j) // also proves that yt-dlp and the process it started are gone
	if !storage.WorkDirSealed(j.WorkDir, j.ID) {
		t.Fatal("the files are not used")
	}
	if bytesIn(j, "video.f137.mp4") != 15 || bytesIn(j, "video.f140.m4a") != 5 || bytesIn(j, "video.temp.mp4") != 0 {
		names, _ := filepath.Glob(filepath.Join(j.WorkDir, "*"))
		t.Errorf("left: %q", names)
	}
}

// Windows ends FFmpeg with the exit code for success, so its files do not count, whatever they are called.
func TestFilesOfFFmpegAreNotUsedAfterACrash(t *testing.T) {
	_, j, _ := pauseSetup(t)
	j.MediaInfo = &job.MediaInfo{Formats: []job.MediaFormat{{FormatID: "137"}, {FormatID: "hls-audio"}}}
	files := map[string]bool{
		"v.f137.mp4": true, "v.fhls-audio.m4a": true, "v.f137.mp4.part": true, "v.mp4.part-Frag3": true, ".godownloader-open": true,
		"v.mp4": false, "v.temp.mp4": false, "v.f137.temp.mp4": false, "v.fr.srt": false, "v.f22.mp4": false,
	}
	for name := range files {
		if err := os.WriteFile(filepath.Join(j.WorkDir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := dropConverted(j); err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		if _, err := os.Stat(filepath.Join(j.WorkDir, name)); (err == nil) != want {
			t.Errorf("%s is there: %v", name, err == nil)
		}
	}
	if storage.ValidateWorkDirMarker(j.WorkDir, j.ID) != nil {
		t.Error("the marker is gone")
	}
}
