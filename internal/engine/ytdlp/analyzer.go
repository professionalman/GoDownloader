package ytdlp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"downloader/internal/job"
	"downloader/internal/networkpolicy"
	"downloader/internal/process"
)

// ytdlpJSON is the raw JSON structure from yt-dlp --dump-json.
type ytdlpJSON struct {
	Title             string                          `json:"title"`
	Duration          float64                         `json:"duration"`
	Thumbnail         string                          `json:"thumbnail"`
	URL               string                          `json:"webpage_url"`
	Formats           []ytdlpFormat                   `json:"formats"`
	Subtitles         map[string][]ytdlpSubtitleEntry `json:"subtitles"`
	AutomaticCaptions map[string][]ytdlpSubtitleEntry `json:"automatic_captions"`
	Language          string                          `json:"language"`
	IsLive            bool                            `json:"is_live"`
}

type ytdlpSubtitleEntry struct {
	Ext      string `json:"ext"`
	URL      string `json:"url"`
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
}

type ytdlpFormat struct {
	FormatID   string  `json:"format_id"`
	Extension  string  `json:"ext"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	FileSize   int64   `json:"filesize"`
	FileSizeAp int64   `json:"filesize_approx"`
	VCodec     string  `json:"vcodec"`
	ACodec     string  `json:"acodec"`
	FPS        float64 `json:"fps"`
	FormatNote string  `json:"format_note"`
	Quality    float64 `json:"quality"`
	TBR        float64 `json:"tbr"`
	ABR        float64 `json:"abr"`
}

// Analyze runs yt-dlp --dump-json to extract media metadata.
func (e *Engine) Analyze(ctx context.Context, url string) (*job.MediaInfo, error) {
	return e.AnalyzeWithPolicy(ctx, url, nil)
}

// AnalyzeWithPolicy applies server-resolved network controls and media authentication without exposing raw flags.
func (e *Engine) AnalyzeWithPolicy(ctx context.Context, url string, policy *networkpolicy.RuntimePolicy) (*job.MediaInfo, error) {
	usageRelease, err := e.AcquireUse()
	if err != nil {
		return nil, fmt.Errorf("cannot start media analysis: %w", err)
	}
	defer usageRelease()

	var authArgs []string
	cleanup := func() {}
	e.mu.RLock()
	provider := e.authProvider
	e.mu.RUnlock()

	if provider != nil {
		var err error
		authArgs, cleanup, err = provider.PrepareAuthArgs(ctx)
		if err != nil {
			return nil, fmt.Errorf("media auth preparation failed: %w", err)
		}
	}
	defer cleanup()

	args := []string{
		"--dump-json",
		"--no-download",
		"--no-playlist",
		"--no-warnings",
	}

	if e.ffmpegPath != "" {
		args = append(args, "--ffmpeg-location", e.ffmpegPath)
	}
	args = appendNetworkArgs(args, policy)
	args = append(args, authArgs...)

	args = append(args, url)

	output, err := e.runAnalysisProcess(ctx, args)
	if err != nil {
		return nil, err
	}

	var raw ytdlpJSON
	if err := json.Unmarshal(output, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse yt-dlp output: %w", err)
	}

	formats := normalizeFormats(raw.Formats)
	applyBitrateSizeEstimates(formats, raw.Formats, raw.Duration)
	bestAudio := selectBestAudioFormat(raw.Formats, formats)
	subtitles := normalizeSubtitles(raw.Subtitles, raw.AutomaticCaptions, raw.Language)

	return &job.MediaInfo{
		Title:           raw.Title,
		Duration:        raw.Duration,
		Thumbnail:       raw.Thumbnail,
		URL:             raw.URL,
		Formats:         formats,
		BestAudioFormat: bestAudio,
		Subtitles:       subtitles,
		IsLive:          raw.IsLive,
	}, nil
}

// analysisSeq gives each supervised analysis process a unique supervisor ID.
var analysisSeq atomic.Uint64

// analysisPipeDrainDelay bounds how long output collection may wait for pipe handles held by descendants after the
// root process exited; the process tree is terminated during teardown regardless.
const analysisPipeDrainDelay = 2 * time.Second

// runAnalysisProcess runs yt-dlp as a supervised, application-owned process tree (Windows Job Object / Unix process
// group) and returns its stdout. On cancellation, deadline or supervisor shutdown the whole tree is terminated, and
// in every case this returns only after the root exited and the remaining tree was torn down, so the caller's
// usage-gate reservation and analysis permit are released only once no yt-dlp process of this analysis remains.
func (e *Engine) runAnalysisProcess(ctx context.Context, args []string) ([]byte, error) {
	e.mu.RLock()
	supervisor := e.supervisor
	e.mu.RUnlock()
	if supervisor == nil {
		supervisor = process.NewSupervisor()
	}

	var stdout, stderr bytes.Buffer
	cmd := e.withRuntimeEnv(exec.Command(e.ytdlpPath, args...))
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = analysisPipeDrainDelay

	proc, err := supervisor.StartOwned(ctx, cmd, process.ProcessSpec{
		ID:      fmt.Sprintf("ytdlp-analysis-%d", analysisSeq.Add(1)),
		Tool:    "yt-dlp",
		Purpose: "analysis",
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("yt-dlp analysis cancelled: %w", ctx.Err())
		}
		return nil, fmt.Errorf("yt-dlp analysis failed: %w", err)
	}
	waitErr := proc.Wait()
	if proc.WasTerminated() || ctx.Err() != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("yt-dlp analysis cancelled: %w", ctx.Err())
		}
		return nil, fmt.Errorf("yt-dlp analysis terminated: %w", process.ErrSupervisorClosed)
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		// The root exited successfully but a descendant still held the output pipes; the root's output was
		// collected and the descendant was terminated when the tree was torn down.
		waitErr = nil
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			return nil, fmt.Errorf("yt-dlp analysis failed: %s", cleanError(stderr.String()))
		}
		return nil, fmt.Errorf("yt-dlp analysis failed: %w", waitErr)
	}
	return stdout.Bytes(), nil
}

// normalizeFormats converts raw yt-dlp formats into clean MediaFormat entries.
func normalizeFormats(rawFormats []ytdlpFormat) []job.MediaFormat {
	var formats []job.MediaFormat

	for _, f := range rawFormats {
		// Skip formats with no useful codec info
		if f.VCodec == "none" && f.ACodec == "none" {
			continue
		}

		// Skip storyboard/mhtml formats
		if f.Extension == "mhtml" {
			continue
		}

		fileSize := f.FileSize
		if fileSize == 0 {
			fileSize = f.FileSizeAp
		}

		resolution := ""
		if f.Width > 0 && f.Height > 0 {
			resolution = strconv.Itoa(f.Width) + "x" + strconv.Itoa(f.Height)
		}

		quality := buildQualityLabel(f)

		vcodec := f.VCodec
		if vcodec == "none" {
			vcodec = ""
		}
		acodec := f.ACodec
		if acodec == "none" {
			acodec = ""
		}

		formats = append(formats, job.MediaFormat{
			FormatID:   f.FormatID,
			Extension:  f.Extension,
			Resolution: resolution,
			FileSize:   fileSize,
			VCodec:     vcodec,
			ACodec:     acodec,
			FPS:        f.FPS,
			Quality:    quality,
			Note:       f.FormatNote,
			ABR:        f.ABR,
		})
	}

	// Sort by quality: video+audio first, then by resolution descending
	sort.Slice(formats, func(i, j int) bool {
		iScore := qualityScore(formats[i])
		jScore := qualityScore(formats[j])
		return iScore > jScore
	})

	return formats
}

// applyBitrateSizeEstimates fills a missing size from the format's total bitrate and the media duration, the way
// yt-dlp's own format table does (filesize_from_tbr: duration × tbr kbit/s × 1000/8, shown there with a "~").
// HLS/DASH formats often carry neither filesize nor filesize_approx in the JSON, so without this every size showed
// "Size unavailable" although `yt-dlp -F` printed one (OBS-5). Reported sizes always win over the estimate.
func applyBitrateSizeEstimates(formats []job.MediaFormat, rawFormats []ytdlpFormat, duration float64) {
	if duration <= 0 {
		return
	}
	tbr := make(map[string]float64, len(rawFormats))
	for _, f := range rawFormats {
		tbr[f.FormatID] = f.TBR
	}
	for i := range formats {
		if formats[i].FileSize > 0 {
			continue
		}
		if rate := tbr[formats[i].FormatID]; rate > 0 {
			formats[i].FileSize = int64(duration * rate * 1000 / 8)
		}
	}
}

// buildQualityLabel generates a human-readable quality string.
func buildQualityLabel(f ytdlpFormat) string {
	if f.VCodec == "none" && f.ACodec != "none" {
		return "audio only"
	}

	if f.Height > 0 {
		label := strconv.Itoa(f.Height) + "p"
		if f.FPS > 30 {
			label += strconv.Itoa(int(f.FPS))
		}
		return label
	}

	if f.FormatNote != "" {
		return f.FormatNote
	}

	return "unknown"
}

// qualityScore assigns a numeric score for sorting.
func qualityScore(f job.MediaFormat) int {
	score := 0

	// Prefer video+audio combined
	if f.VCodec != "" && f.ACodec != "" {
		score += 100000
	}

	// Prefer video over audio-only
	if f.VCodec != "" {
		score += 50000
	}

	// Use resolution height for ranking
	if f.Resolution != "" {
		parts := strings.Split(f.Resolution, "x")
		if len(parts) == 2 {
			h, _ := strconv.Atoi(parts[1])
			score += h
		}
	}

	return score
}

// cleanError extracts meaningful error text from yt-dlp stderr.
// jsRuntimeMarkers are lower-case yt-dlp messages indicating a missing JavaScript runtime or challenge-solver
// component (recent YouTube extraction requires an external runtime such as Deno plus yt-dlp-ejs).
var jsRuntimeMarkers = []string{
	"javascript runtime",
	"js runtime",
	"challenge solving failed",
	"n challenge",
	"signature solving failed",
	"yt-dlp-ejs",
	"--remote-components",
}

// jsRuntimeHint is appended to yt-dlp failures that indicate a missing JavaScript runtime. GoDownloader installs
// Deno only when the user asks (Settings > Dependencies) and never enables remote challenge-solver downloads.
const jsRuntimeHint = " (This site may require a JavaScript runtime for yt-dlp, such as Deno. Install Deno in Settings > Dependencies (then restart GoDownloader), or install it yourself and add it to PATH, and retry.)"

// ffmpegMissingMarkers are lower-case yt-dlp messages for a missing FFmpeg or FFprobe.
var ffmpegMissingMarkers = []string{
	"ffmpeg is not installed",
	"ffmpeg not found",
	"ffprobe not found",
	"ffprobe and ffmpeg not found",
}

// ffmpegHint is appended to yt-dlp failures caused by a missing FFmpeg/FFprobe. GoDownloader installs them only when
// the user asks (Settings > Dependencies).
const ffmpegHint = " (This download needs FFmpeg and FFprobe. Install FFmpeg in Settings > Dependencies (then restart GoDownloader), or install FFmpeg with FFprobe in the same folder yourself, restart, and check Settings > Dependencies.)"

// signInMarkers are lower-case yt-dlp messages for sites that refuse anonymous access (YouTube's bot check, Vimeo,
// Reddit and others that require a logged-in account).
var signInMarkers = []string{
	"sign in to confirm",
	"not a bot",
	"only works when logged-in",
	"account authentication is required",
	"login required",
	"requires authentication",
	"use --cookies-from-browser or --cookies",
}

// signInHint is appended to yt-dlp failures where the site requires a signed-in account.
const signInHint = " (This site requires you to be signed in. In Settings > Media Auth, choose a browser where you are signed in to this site, or upload a cookies file, and retry. If you already did, sign in again in that browser: the saved sign-in may have expired.)"

// withSignInHint appends signInHint when the yt-dlp output shows the site refused anonymous access.
func withSignInHint(output, msg string) string {
	lower := strings.ToLower(output)
	for _, marker := range signInMarkers {
		if strings.Contains(lower, marker) {
			return msg + signInHint
		}
	}
	return msg
}

// withHints applies every applicable remedy hint to a yt-dlp failure message.
func withHints(output, msg string) string {
	return withSignInHint(output, withFFmpegHint(output, withJSRuntimeHint(output, msg)))
}

// withFFmpegHint appends ffmpegHint when output reports a missing FFmpeg or FFprobe.
func withFFmpegHint(output, msg string) string {
	lower := strings.ToLower(output)
	for _, marker := range ffmpegMissingMarkers {
		if strings.Contains(lower, marker) {
			return msg + ffmpegHint
		}
	}
	return msg
}

// withJSRuntimeHint appends jsRuntimeHint to msg when the yt-dlp output indicates a missing JavaScript runtime.
func withJSRuntimeHint(output, msg string) string {
	lower := strings.ToLower(output)
	for _, marker := range jsRuntimeMarkers {
		if strings.Contains(lower, marker) {
			return msg + jsRuntimeHint
		}
	}
	return msg
}

func cleanError(stderr string) string {
	return withHints(stderr, cleanErrorLine(stderr))
}

func cleanErrorLine(stderr string) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.Contains(line, "ERROR") {
			// Strip the "ERROR:" prefix
			if idx := strings.Index(line, "ERROR:"); idx >= 0 {
				return strings.TrimSpace(line[idx+6:])
			}
			return line
		}
	}
	if len(lines) > 0 {
		return lines[len(lines)-1]
	}
	return "unknown error"
}

// selectBestAudioFormat resolves the best audio-only format matching yt-dlp's bestaudio stream selection.
func selectBestAudioFormat(rawFormats []ytdlpFormat, normalizedFormats []job.MediaFormat) *job.MediaFormat {
	rawMap := make(map[string]ytdlpFormat)
	for _, rf := range rawFormats {
		rawMap[rf.FormatID] = rf
	}

	var audioCandidates []job.MediaFormat
	for _, f := range normalizedFormats {
		// Must be audio-only: no video codec, has audio codec
		if (f.VCodec == "" || f.VCodec == "none") && (f.ACodec != "" && f.ACodec != "none") {
			audioCandidates = append(audioCandidates, f)
		}
	}

	if len(audioCandidates) == 0 {
		return nil
	}

	sort.Slice(audioCandidates, func(i, j int) bool {
		a := audioCandidates[i]
		b := audioCandidates[j]
		rawA := rawMap[a.FormatID]
		rawB := rawMap[b.FormatID]

		// 1. Audio Bitrate (ABR)
		if rawA.ABR != rawB.ABR {
			return rawA.ABR > rawB.ABR
		}
		// 2. Total Bitrate (TBR)
		if rawA.TBR != rawB.TBR {
			return rawA.TBR > rawB.TBR
		}
		// 3. Codec preference (opus > mp4a / aac > others)
		prefA := audioCodecPriority(a.ACodec)
		prefB := audioCodecPriority(b.ACodec)
		if prefA != prefB {
			return prefA < prefB
		}
		// 4. FileSize / FileSizeAp: the larger file wins (the comparison was inverted and picked the smaller one).
		if b.FileSize != a.FileSize {
			return a.FileSize > b.FileSize
		}
		return a.FormatID < b.FormatID
	})

	best := audioCandidates[0]
	return &best
}

func audioCodecPriority(acodec string) int {
	ac := strings.ToLower(acodec)
	if strings.Contains(ac, "opus") {
		return 1
	}
	if strings.Contains(ac, "mp4a") || strings.Contains(ac, "aac") {
		return 2
	}
	return 3
}

// normalizeSubtitles processes raw subtitle dictionaries into a clean, safe, deduplicated SubtitleCapabilities object.
func normalizeSubtitles(rawSubs map[string][]ytdlpSubtitleEntry, rawAuto map[string][]ytdlpSubtitleEntry, spokenLang string) *job.SubtitleCapabilities {
	tracksMap := make(map[string]*job.SubtitleTrack)
	formatSets := make(map[string]map[string]struct{})
	cleanSpoken := strings.ToLower(strings.TrimSpace(spokenLang))

	// 1. Process manual subtitles
	for langKey, entries := range rawSubs {
		lang := strings.TrimSpace(langKey)
		if lang == "" {
			continue
		}
		var name string
		fset := make(map[string]struct{})
		for _, e := range entries {
			ext := strings.TrimSpace(e.Ext)
			if ext != "" {
				fset[ext] = struct{}{}
			}
			if name == "" && strings.TrimSpace(e.Name) != "" {
				name = strings.TrimSpace(e.Name)
			}
		}

		tracksMap[lang] = &job.SubtitleTrack{
			Language: lang,
			Name:     name,
			Manual:   true,
			Auto:     false,
		}
		formatSets[lang] = fset
	}

	// 2. Process automatic captions — filter out translated auto-captions so only genuine native/source auto tracks enter Tracks
	for langKey, entries := range rawAuto {
		lang := strings.TrimSpace(langKey)
		if lang == "" {
			continue
		}

		// Filter out auto-translated caption variants
		if !isNativeAutoCaption(lang, entries, rawSubs, rawAuto, cleanSpoken) {
			continue
		}

		var name string
		fset := make(map[string]struct{})
		for _, e := range entries {
			ext := strings.TrimSpace(e.Ext)
			if ext != "" {
				fset[ext] = struct{}{}
			}
			if name == "" && strings.TrimSpace(e.Name) != "" {
				name = strings.TrimSpace(e.Name)
			}
		}

		if existing, ok := tracksMap[lang]; ok {
			existing.Auto = true
			if existing.Name == "" && name != "" {
				existing.Name = name
			}
			for ext := range fset {
				formatSets[lang][ext] = struct{}{}
			}
		} else {
			tracksMap[lang] = &job.SubtitleTrack{
				Language: lang,
				Name:     name,
				Manual:   false,
				Auto:     true,
			}
			formatSets[lang] = fset
		}
	}

	// 3. Convert map to sorted slice
	tracks := make([]job.SubtitleTrack, 0, len(tracksMap))
	for lang, track := range tracksMap {
		var formats []string
		if fset, ok := formatSets[lang]; ok {
			for ext := range fset {
				formats = append(formats, ext)
			}
			sort.Strings(formats)
		}
		track.Formats = formats
		tracks = append(tracks, *track)
	}

	sort.Slice(tracks, func(i, j int) bool {
		return tracks[i].Language < tracks[j].Language
	})

	// 4. Discover English translation capability
	englishTranslationAvailable := false
	translationLanguageKey := ""

	for k, entries := range rawAuto {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "en" || strings.HasPrefix(lk, "en-") || strings.HasPrefix(lk, "en_") {
			for _, e := range entries {
				if isEnglishTranslationEntry(e, k, rawSubs, rawAuto, cleanSpoken) {
					englishTranslationAvailable = true
					translationLanguageKey = strings.TrimSpace(k)
					break
				}
			}
			if englishTranslationAvailable {
				break
			}
		}
	}

	return &job.SubtitleCapabilities{
		Tracks:                      tracks,
		EnglishTranslationAvailable: englishTranslationAvailable,
		TranslationLanguageKey:      translationLanguageKey,
	}
}

// isEnglishTranslationEntry checks if an automatic caption entry represents a genuine translated-to-English caption.
func isEnglishTranslationEntry(entry ytdlpSubtitleEntry, langKey string, rawSubs map[string][]ytdlpSubtitleEntry, rawAuto map[string][]ytdlpSubtitleEntry, cleanSpoken string) bool {
	lk := strings.ToLower(strings.TrimSpace(langKey))
	if lk != "en" && !strings.HasPrefix(lk, "en-") && !strings.HasPrefix(lk, "en_") {
		return false
	}

	// 1. Check entry name for explicit translation keywords
	nameLower := strings.ToLower(entry.Name)
	if strings.Contains(nameLower, "translat") || strings.Contains(nameLower, " from ") {
		return true
	}

	// 2. Inspect URL parameters for YouTube timedtext translation markers (e.g. tlang=en)
	if entry.URL != "" {
		if parsedURL, err := url.Parse(entry.URL); err == nil {
			q := parsedURL.Query()
			tlang := strings.ToLower(strings.TrimSpace(q.Get("tlang")))
			lang := strings.ToLower(strings.TrimSpace(q.Get("lang")))

			if tlang == "en" || strings.HasPrefix(tlang, "en-") || strings.HasPrefix(tlang, "en_") {
				return true
			}
			// If URL has lang=en and no tlang, it is definitely a native English auto-caption, not a translation.
			if (lang == "en" || strings.HasPrefix(lang, "en-") || strings.HasPrefix(lang, "en_")) && tlang == "" {
				return false
			}
		}
	}

	// 3. Check for presence of -orig tracks in rawAuto
	hasNonEnglishOrig := false
	hasEnglishOrig := false
	for k := range rawAuto {
		kLower := strings.ToLower(strings.TrimSpace(k))
		if strings.HasSuffix(kLower, "-orig") {
			if strings.HasPrefix(kLower, "en") {
				hasEnglishOrig = true
			} else {
				hasNonEnglishOrig = true
			}
		}
	}

	if hasEnglishOrig {
		return false
	}
	if hasNonEnglishOrig && !strings.HasSuffix(lk, "-orig") {
		return true
	}

	// 4. If spoken language is explicitly known and non-English
	isSpokenEnglish := cleanSpoken == "en" || strings.HasPrefix(cleanSpoken, "en-") || strings.HasPrefix(cleanSpoken, "en_")
	if cleanSpoken != "" {
		if isSpokenEnglish {
			return false
		}
		if !strings.HasSuffix(lk, "-orig") {
			return true
		}
	}

	// 5. Check if there are non-English manual tracks
	hasNonEnglishManual := false
	hasEnglishManual := false
	for k := range rawSubs {
		kLower := strings.ToLower(strings.TrimSpace(k))
		if kLower == "en" || strings.HasPrefix(kLower, "en-") || strings.HasPrefix(kLower, "en_") {
			hasEnglishManual = true
		} else {
			hasNonEnglishManual = true
		}
	}
	if hasNonEnglishManual && !hasEnglishManual && !strings.HasSuffix(lk, "-orig") {
		return true
	}

	return false
}

// isNativeAutoCaption determines if an entry in raw.AutomaticCaptions represents a genuine native/source auto-caption track.
func isNativeAutoCaption(langKey string, entries []ytdlpSubtitleEntry, rawSubs map[string][]ytdlpSubtitleEntry, rawAuto map[string][]ytdlpSubtitleEntry, cleanSpoken string) bool {
	lk := strings.ToLower(strings.TrimSpace(langKey))
	if lk == "" {
		return false
	}

	// 1. Explicit native markers in language key
	// If the key explicitly ends with "-orig" (e.g. "pa-orig", "en-orig"), it is an original source caption.
	if strings.HasSuffix(lk, "-orig") {
		return true
	}

	// 2. Check each entry's URL and Name for translation indicators
	hasTlang := false
	hasTranslationName := false
	hasOriginalName := false

	for _, e := range entries {
		nameLower := strings.ToLower(e.Name)
		if strings.Contains(nameLower, " from ") || strings.Contains(nameLower, "translat") {
			hasTranslationName = true
		}
		if strings.Contains(nameLower, "original") {
			hasOriginalName = true
		}

		if e.URL != "" {
			if parsedURL, err := url.Parse(e.URL); err == nil {
				q := parsedURL.Query()
				tlang := strings.ToLower(strings.TrimSpace(q.Get("tlang")))
				if tlang != "" {
					hasTlang = true
				}
			}
		}
	}

	// If any entry has a tlang parameter in its URL, it is an auto-translation
	if hasTlang {
		return false
	}

	// If entry name mentions "from <language>" or "translated", it is an auto-translation
	if hasTranslationName {
		return false
	}

	// If entry name explicitly contains "original", it is native
	if hasOriginalName {
		return true
	}

	// 3. Inspect if rawAuto contains any "-orig" tracks
	// If rawAuto has a "-orig" track (e.g. "pa-orig"), then other non-orig tracks that differ in language
	// are translations.
	var origLangs []string
	for k := range rawAuto {
		kLower := strings.ToLower(strings.TrimSpace(k))
		if strings.HasSuffix(kLower, "-orig") {
			origLangs = append(origLangs, strings.TrimSuffix(kLower, "-orig"))
		}
	}

	if len(origLangs) > 0 {
		baseLang := lk
		if idx := strings.Index(lk, "-"); idx > 0 {
			baseLang = lk[:idx]
		}
		for _, o := range origLangs {
			if lk == o || baseLang == o {
				return true
			}
		}
		return false
	}

	// 4. Check spoken language metadata if available
	if cleanSpoken != "" {
		baseSpoken := cleanSpoken
		if idx := strings.Index(cleanSpoken, "-"); idx > 0 {
			baseSpoken = cleanSpoken[:idx]
		}
		baseLang := lk
		if idx := strings.Index(lk, "-"); idx > 0 {
			baseLang = lk[:idx]
		}

		if lk == cleanSpoken || baseLang == baseSpoken {
			return true
		}
		return false
	}

	// 5. Check if there are non-English manual tracks
	var manualLangs []string
	for k := range rawSubs {
		manualLangs = append(manualLangs, strings.ToLower(strings.TrimSpace(k)))
	}
	if len(manualLangs) > 0 {
		baseLang := lk
		if idx := strings.Index(lk, "-"); idx > 0 {
			baseLang = lk[:idx]
		}
		for _, m := range manualLangs {
			baseManual := m
			if idx := strings.Index(m, "-"); idx > 0 {
				baseManual = m[:idx]
			}
			if lk == m || baseLang == baseManual {
				return true
			}
		}
	}

	return true
}
