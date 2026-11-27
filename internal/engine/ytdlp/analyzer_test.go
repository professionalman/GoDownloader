package ytdlp

import (
	"strings"
	"testing"
)

func TestNormalizeFormats(t *testing.T) {
	raw := []ytdlpFormat{
		{
			FormatID:   "137",
			Extension:  "mp4",
			Width:      1920,
			Height:     1080,
			FileSize:   100000000,
			VCodec:     "avc1.640028",
			ACodec:     "none",
			FPS:        60,
			FormatNote: "1080p60",
		},
		{
			FormatID:   "140",
			Extension:  "m4a",
			Width:      0,
			Height:     0,
			FileSize:   5000000,
			VCodec:     "none",
			ACodec:     "mp4a.40.2",
			FPS:        0,
			FormatNote: "medium quality audio",
		},
		{
			FormatID:   "22",
			Extension:  "mp4",
			Width:      1280,
			Height:     720,
			FileSize:   50000000,
			VCodec:     "avc1.64001f",
			ACodec:     "mp4a.40.2",
			FPS:        30,
			FormatNote: "720p",
		},
		{
			// Skip format (both none)
			FormatID:  "sb0",
			Extension: "mhtml",
			VCodec:    "none",
			ACodec:    "none",
		},
	}

	formats := normalizeFormats(raw)

	if len(formats) != 3 {
		t.Fatalf("expected 3 normalized formats, got %d", len(formats))
	}

	// Format 22 has both video and audio, so it should be ranked first by qualityScore
	if formats[0].FormatID != "22" {
		t.Errorf("expected format 22 (video+audio) to be first, got %s", formats[0].FormatID)
	}

	if formats[0].Quality != "720p" {
		t.Errorf("expected quality 720p, got %s", formats[0].Quality)
	}

	// Format 137 is video-only 1080p
	found137 := false
	for _, f := range formats {
		if f.FormatID == "137" {
			found137 = true
			if f.Quality != "1080p60" {
				t.Errorf("expected quality 1080p60, got %s", f.Quality)
			}
			if f.Resolution != "1920x1080" {
				t.Errorf("expected resolution 1920x1080, got %s", f.Resolution)
			}
		}
	}
	if !found137 {
		t.Error("format 137 not found in normalized output")
	}

	// Audio-only format
	found140 := false
	for _, f := range formats {
		if f.FormatID == "140" {
			found140 = true
			if f.Quality != "audio only" {
				t.Errorf("expected quality 'audio only', got %s", f.Quality)
			}
		}
	}
	if !found140 {
		t.Error("format 140 not found in normalized output")
	}
}

func TestCleanError(t *testing.T) {
	stderr := `[youtube] Extracting URL...
ERROR: [youtube] dQw4w9WgXcQ: Video unavailable. This video is private
`
	cleaned := cleanError(stderr)
	expected := "[youtube] dQw4w9WgXcQ: Video unavailable. This video is private"
	if cleaned != expected {
		t.Errorf("expected clean error %q, got %q", expected, cleaned)
	}
}

func TestSelectBestAudioFormat(t *testing.T) {
	// 1. Multiple audio-only formats: should select highest ABR (format 251 - 160k opus)
	raw := []ytdlpFormat{
		{FormatID: "137", VCodec: "avc1.640028", ACodec: "none", FileSize: 100000000},
		{FormatID: "140", VCodec: "none", ACodec: "mp4a.40.2", ABR: 128, FileSize: 5000000},
		{FormatID: "251", VCodec: "none", ACodec: "opus", ABR: 160, FileSize: 6000000},
		{FormatID: "249", VCodec: "none", ACodec: "opus", ABR: 50, FileSize: 2000000},
		{FormatID: "22", VCodec: "avc1", ACodec: "mp4a", ABR: 192, FileSize: 50000000}, // Combined - excluded
	}

	norm := normalizeFormats(raw)
	best := selectBestAudioFormat(raw, norm)

	if best == nil {
		t.Fatal("expected best audio format to be selected, got nil")
	}
	if best.FormatID != "251" {
		t.Fatalf("expected format 251 (highest ABR audio), got %s", best.FormatID)
	}

	// 2. Excludes video-only and combined formats
	rawVideoOnly := []ytdlpFormat{
		{FormatID: "137", VCodec: "avc1.640028", ACodec: "none", FileSize: 100000000},
		{FormatID: "22", VCodec: "avc1.64001f", ACodec: "mp4a.40.2", FileSize: 50000000},
	}
	normVideoOnly := normalizeFormats(rawVideoOnly)
	bestNone := selectBestAudioFormat(rawVideoOnly, normVideoOnly)
	if bestNone != nil {
		t.Fatalf("expected nil when no audio-only format exists, got %+v", bestNone)
	}

	// 3. Fallback to filesize_approx when filesize is 0
	rawApprox := []ytdlpFormat{
		{FormatID: "140", VCodec: "none", ACodec: "mp4a.40.2", FileSize: 0, FileSizeAp: 5900000, ABR: 128},
	}
	normApprox := normalizeFormats(rawApprox)
	if len(normApprox) != 1 || normApprox[0].FileSize != 5900000 {
		t.Fatalf("expected filesize_approx 5900000, got %+v", normApprox)
	}
	bestApprox := selectBestAudioFormat(rawApprox, normApprox)
	if bestApprox == nil || bestApprox.FormatID != "140" || bestApprox.FileSize != 5900000 {
		t.Fatalf("expected best audio format 140 with approx size 5900000, got %+v", bestApprox)
	}
}

// A missing FFmpeg/FFprobe reported by yt-dlp produces an actionable message instead of a generic failure.
func TestWithFFmpegHint(t *testing.T) {
	for _, stderr := range []string{
		"ERROR: You have requested merging of multiple formats but ffmpeg is not installed. Aborting due to --abort-on-error",
		"ERROR: Postprocessing: ffprobe and ffmpeg not found. Please install or provide the path using --ffmpeg-location",
		"ERROR: ffmpeg not found. Please install or provide the path using --ffmpeg-location",
	} {
		got := withFFmpegHint(stderr, cleanErrorLine(stderr))
		if !strings.Contains(got, "needs FFmpeg and FFprobe") || !strings.Contains(got, "Settings → Dependencies") {
			t.Errorf("no FFmpeg guidance for %q: %q", stderr, got)
		}
	}
	if got := withFFmpegHint("ERROR: Unsupported URL", "Unsupported URL"); got != "Unsupported URL" {
		t.Errorf("unrelated error changed: %q", got)
	}
}

// OBS-5: HLS formats without filesize/filesize_approx get yt-dlp's own bitrate × duration estimate.
func TestApplyBitrateSizeEstimates(t *testing.T) {
	raw := []ytdlpFormat{
		{FormatID: "hls-2638", VCodec: "avc1.64001F", ACodec: "none", Width: 1280, Height: 720, TBR: 2638},
		{FormatID: "known", VCodec: "avc1", ACodec: "mp4a", Width: 640, Height: 360, FileSize: 12345, TBR: 900},
		{FormatID: "nobitrate", VCodec: "none", ACodec: "mp4a.40.2"},
	}
	formats := normalizeFormats(raw)
	applyBitrateSizeEstimates(formats, raw, 597)
	got := map[string]int64{}
	for _, f := range formats {
		got[f.FormatID] = f.FileSize
	}
	// 597 s × 2638 kbit/s × 1000/8 = 196,860,750 B = 187.74 MiB (yt-dlp -F printed "~187.74MiB" for the Big Buck Bunny 720p HLS).
	if got["hls-2638"] != 196860750 {
		t.Errorf("hls estimate = %d, want 196860750", got["hls-2638"])
	}
	if got["known"] != 12345 {
		t.Errorf("reported size overwritten: %d", got["known"])
	}
	if got["nobitrate"] != 0 {
		t.Errorf("size invented without a bitrate: %d", got["nobitrate"])
	}

	untouched := normalizeFormats(raw)
	applyBitrateSizeEstimates(untouched, raw, 0)
	for _, f := range untouched {
		if f.FormatID == "hls-2638" && f.FileSize != 0 {
			t.Error("estimate made without a duration")
		}
	}
}
