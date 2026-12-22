package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ytdlp runs yt-dlp (https://github.com/yt-dlp/yt-dlp), which knows how to get a video's audio
// and captions from YouTube and keeps up when YouTube changes. It is a separate program, shipped
// in this source plugin's own folder next to source-type(.exe). Without it, the source plugin can
// still browse, but not download.
//
// Only this source plugin's folder is looked in, not PATH: a source plugin uses nothing on the
// computer outside its own folder, so it keeps working when source plugins are sandboxed.
type ytdlp struct {
	path string   // the program
	js   string   // yt-dlp's JavaScript runtime, as --js-runtimes takes it ("deno:<path>"); "" = let yt-dlp look
	env  []string // extra environment; tests use it

	mu    sync.Mutex
	cache map[string]cachedInfo
}

type cachedInfo struct {
	info *ytInfo
	at   time.Time
}

// infoTTL is how long a video's details are reused. YouTube's links to caption files last for
// hours; twenty minutes keeps them fresh and still saves a run per click.
const infoTTL = 20 * time.Minute

// findYtdlp returns yt-dlp in the folder of this program, or nil if it is not there.
//
// yt-dlp needs a JavaScript runtime to read YouTube's player. If Deno, Node or Bun is in the same
// folder (in that order of preference, as yt-dlp's own), yt-dlp is told to use it; otherwise
// yt-dlp looks for one itself.
func findYtdlp() *ytdlp {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	dir := filepath.Dir(exe)
	path := programIn(dir, "yt-dlp")
	if path == "" {
		return nil
	}
	y := newYtdlp(path)
	for _, runtime := range []string{"deno", "node", "bun"} {
		if p := programIn(dir, runtime); p != "" {
			y.js = runtime + ":" + p
			break
		}
	}
	return y
}

// programIn returns the path of a program in dir, or "" if it is not there.
func programIn(dir, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return ""
	}
	return path
}

// args is what every run of yt-dlp starts with.
func (y *ytdlp) args(more ...string) []string {
	args := slices.Clone(baseArgs)
	if y.js != "" {
		args = append(args, "--js-runtimes", y.js)
	}
	return append(args, more...)
}

func newYtdlp(path string) *ytdlp {
	return &ytdlp{path: path, cache: map[string]cachedInfo{}}
}

// ytInfo is the part of yt-dlp's JSON description of a video this source plugin reads.
type ytInfo struct {
	ID                string             `json:"id"`
	Title             string             `json:"title"`
	Duration          float64            `json:"duration"`
	Channel           string             `json:"channel"`
	Uploader          string             `json:"uploader"`
	UploadDate        string             `json:"upload_date"` // YYYYMMDD
	Language          string             `json:"language"`
	Description       string             `json:"description"`
	LiveStatus        string             `json:"live_status"`
	Formats           []ytFormat         `json:"formats"`
	Subtitles         map[string][]ytSub `json:"subtitles"`
	AutomaticCaptions map[string][]ytSub `json:"automatic_captions"`
}

type ytFormat struct {
	FormatID   string  `json:"format_id"`
	Ext        string  `json:"ext"`
	ACodec     string  `json:"acodec"`
	VCodec     string  `json:"vcodec"`
	ABR        float64 `json:"abr"`
	Filesize   int64   `json:"filesize"`
	Protocol   string  `json:"protocol"`
	FormatNote string  `json:"format_note"`
	Language   string  `json:"language"` // an audio track's language, on a dubbed video
}

type ytSub struct {
	Ext  string `json:"ext"`
	URL  string `json:"url"`
	Name string `json:"name"`
}

func watchURL(videoID string) string { return "https://www.youtube.com/watch?v=" + videoID }

// baseArgs keep yt-dlp to what this source plugin expects, whatever the user's own yt-dlp setup
// says.
var baseArgs = []string{"--ignore-config", "--no-playlist", "--no-warnings", "--no-color"}

// info returns yt-dlp's description of a video. It downloads nothing but the description.
func (y *ytdlp) info(ctx context.Context, videoID string) (*ytInfo, error) {
	y.mu.Lock()
	c, ok := y.cache[videoID]
	y.mu.Unlock()
	if ok && time.Since(c.at) < infoTTL {
		return c.info, nil
	}

	cmd := exec.CommandContext(ctx, y.path, y.args("--dump-single-json", "--skip-download", "--", watchURL(videoID))...)
	cmd.Env = append(os.Environ(), y.env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, newError(codeCancelled, "Cancelled.")
		}
		return nil, ytdlpError(err, stderr.String())
	}
	var info ytInfo
	if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
		logf("yt-dlp: reading its answer: %v", err)
		return nil, newError(codeInternal, "yt-dlp gave an answer this plugin does not understand.")
	}

	y.mu.Lock()
	for id, c := range y.cache { // keep the cache from growing without end
		if time.Since(c.at) >= infoTTL {
			delete(y.cache, id)
		}
	}
	y.cache[videoID] = cachedInfo{info: &info, at: time.Now()}
	y.mu.Unlock()
	return &info, nil
}

// forget drops a video's cached description, so the next call asks yt-dlp again.
func (y *ytdlp) forget(videoID string) {
	y.mu.Lock()
	delete(y.cache, videoID)
	y.mu.Unlock()
}

// stream runs yt-dlp to download one format of a video, and returns its bytes as they arrive. The
// reader fails, rather than ending, if yt-dlp fails part-way, so a half file is never taken for a
// whole one. onProgress gets 0–100 when yt-dlp knows how far it is. Closing the reader stops
// yt-dlp.
func (y *ytdlp) stream(ctx context.Context, videoID, formatID string, onProgress func(percent int)) io.ReadCloser {
	ctx, cancel := context.WithCancel(ctx)
	args := y.args(
		"--format", formatID,
		"--output", "-", // the file's bytes on stdout
		"--no-part",
		"--newline", "--progress",
		"--progress-template", "download:freedom %(progress.downloaded_bytes)s %(progress.total_bytes)s %(progress.total_bytes_estimate)s",
		"--", watchURL(videoID))
	cmd := exec.CommandContext(ctx, y.path, args...)
	cmd.Env = append(os.Environ(), y.env...)

	pr, pw := io.Pipe()
	errLines := &lastLines{}
	stderr := newLineWriter(func(line string) {
		if percent, ok := parseProgress(line); ok {
			onProgress(percent)
			return
		}
		errLines.add(line)
	})
	cmd.Stdout, cmd.Stderr = pw, stderr
	go func() {
		err := cmd.Run()
		stderr.Flush()
		switch {
		case err == nil:
			pw.Close()
		case ctx.Err() != nil:
			pw.CloseWithError(newError(codeCancelled, "Cancelled."))
		default:
			pw.CloseWithError(ytdlpError(err, errLines.String()))
		}
	}()
	return &stoppingReader{PipeReader: pr, stop: cancel}
}

type stoppingReader struct {
	*io.PipeReader
	stop context.CancelFunc
}

func (r *stoppingReader) Close() error {
	r.stop()
	return r.PipeReader.Close()
}

// parseProgress reads one of the progress lines asked for with --progress-template:
// "freedom <downloaded> <total> <estimate>", where unknown numbers are "NA".
func parseProgress(line string) (int, bool) {
	fields := strings.Fields(line)
	if len(fields) != 4 || fields[0] != "freedom" {
		return 0, false
	}
	done, err := strconv.ParseFloat(fields[1], 64)
	if err != nil {
		return 0, true // a progress line, but nothing to report yet
	}
	for _, f := range fields[2:] {
		if total, err := strconv.ParseFloat(f, 64); err == nil && total > 0 {
			return min(100, int(done*100/total)), true
		}
	}
	return 0, true
}

// pickAudio chooses what to download for transcription: the smallest audio-only format that is
// still good enough for speech. Orbuzo needs speech, not music, so about 48 kbit/s is plenty.
func pickAudio(info *ytInfo) (ytFormat, bool) {
	var audio []ytFormat
	for _, f := range info.Formats {
		if f.ACodec != "" && f.ACodec != "none" && (f.VCodec == "none" || f.VCodec == "") && strings.HasPrefix(f.Protocol, "http") {
			audio = append(audio, f)
		}
	}
	// A video dubbed into other languages has an audio track per language. Take the original.
	if original := slices.DeleteFunc(slices.Clone(audio), func(f ytFormat) bool {
		return !strings.Contains(strings.ToLower(f.FormatNote), "original")
	}); len(original) > 0 {
		audio = original
	}
	// YouTube also offers "DRC" copies with the volume evened out. They are the same speech.
	if plain := slices.DeleteFunc(slices.Clone(audio), func(f ytFormat) bool {
		return strings.HasSuffix(f.FormatID, "-drc")
	}); len(plain) > 0 {
		audio = plain
	}
	if len(audio) > 0 {
		const enough = 45 // kbit/s
		slices.SortStableFunc(audio, func(a, b ytFormat) int {
			aOK, bOK := a.ABR >= enough, b.ABR >= enough
			switch {
			case aOK != bOK: // good enough beats too thin
				if aOK {
					return -1
				}
				return 1
			case aOK && a.ABR != b.ABR: // among good enough, the smallest
				return cmpFloat(a.ABR, b.ABR)
			case !aOK && a.ABR != b.ABR: // among too thin, the best
				return cmpFloat(b.ABR, a.ABR)
			case a.Ext != b.Ext: // m4a plays everywhere
				if a.Ext == "m4a" {
					return -1
				}
				if b.Ext == "m4a" {
					return 1
				}
			}
			return 0
		})
		return audio[0], true
	}

	// No audio-only format: the smallest file that has sound at all.
	var withSound []ytFormat
	for _, f := range info.Formats {
		if f.ACodec != "" && f.ACodec != "none" && strings.HasPrefix(f.Protocol, "http") {
			withSound = append(withSound, f)
		}
	}
	if len(withSound) == 0 {
		return ytFormat{}, false
	}
	slices.SortStableFunc(withSound, func(a, b ytFormat) int {
		switch {
		case a.Filesize > 0 && b.Filesize > 0:
			return int(a.Filesize - b.Filesize)
		case a.Filesize > 0:
			return -1
		case b.Filesize > 0:
			return 1
		}
		return 0
	})
	return withSound[0], true
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// A caption track, as this source plugin offers it. id is "sub:<lang>" for captions the channel
// wrote, "auto:<lang>" for YouTube's automatic ones.
type ytTrack struct {
	captionTrack
	url string
}

// spokenLanguage is the language the video was made in. On a dubbed video yt-dlp's own "language"
// can be the dub's — the one YouTube plays by default — so the audio track marked "original" wins.
func spokenLanguage(info *ytInfo) string {
	for _, f := range info.Formats {
		if f.Language != "" && strings.Contains(strings.ToLower(f.FormatNote), "original") {
			return f.Language
		}
	}
	return info.Language
}

// captionTracks lists a video's text captions, the best first: the channel's own captions in the
// video's language, then its other captions, then YouTube's automatic captions of the speech.
// YouTube also offers machine translations of the automatic captions into a hundred languages;
// those are left out — they are not what was said.
//
// The order and the ids must come out the same every time: the host lists the tracks with one call
// and downloads one by its id with the next.
func captionTracks(info *ytInfo) []ytTrack {
	spoken := spokenLanguage(info)
	var own, auto []ytTrack
	for lang, subs := range info.Subtitles {
		if lang == "live_chat" {
			continue
		}
		if s, ok := vttOf(subs); ok {
			own = append(own, ytTrack{captionTrack: captionTrack{ID: "sub:" + lang, Language: ptr(lang), Label: label(s.Name, lang), Format: "vtt"}, url: s.URL})
		}
	}
	slices.SortFunc(own, func(a, b ytTrack) int {
		aMain, bMain := sameLanguage(*a.Language, spoken), sameLanguage(*b.Language, spoken)
		if aMain != bMain {
			if aMain {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})

	// The automatic captions of the speech itself are "<lang>-orig", one per audio track: a video
	// dubbed into English has "ru-orig" for what was said and "en-orig" for the dub. The original
	// comes first. Older answers have no "-orig"; then the spoken language is the one.
	var picks []string
	for lang := range info.AutomaticCaptions {
		if strings.HasSuffix(lang, "-orig") {
			picks = append(picks, lang)
		}
	}
	if len(picks) == 0 && spoken != "" {
		if _, ok := info.AutomaticCaptions[spoken]; ok {
			picks = append(picks, spoken)
		}
	}
	slices.SortFunc(picks, func(a, b string) int {
		aMain, bMain := sameLanguage(strings.TrimSuffix(a, "-orig"), spoken), sameLanguage(strings.TrimSuffix(b, "-orig"), spoken)
		if aMain != bMain {
			if aMain {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	for _, pick := range picks {
		s, ok := vttOf(info.AutomaticCaptions[pick])
		if !ok {
			continue
		}
		lang := strings.TrimSuffix(pick, "-orig")
		name := label(strings.TrimSpace(strings.TrimSuffix(s.Name, "(Original)")), lang)
		kind := " (automatic)"
		if spoken != "" && !sameLanguage(lang, spoken) && len(picks) > 1 {
			kind = " (automatic, of the dub)" // what the dubbed voice says, not the original speech
		}
		auto = append(auto, ytTrack{captionTrack: captionTrack{ID: "auto:" + lang, Language: ptr(lang), Label: name + kind, Format: "vtt", Generated: true}, url: s.URL})
	}
	return append(own, auto...)
}

func vttOf(subs []ytSub) (ytSub, bool) {
	for _, s := range subs {
		if s.Ext == "vtt" && s.URL != "" {
			return s, true
		}
	}
	return ytSub{}, false
}

func label(name, lang string) string {
	if name != "" {
		return name
	}
	return lang
}

// sameLanguage compares "en" with "en-US" as the same language.
func sameLanguage(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, _, _ = strings.Cut(a, "-")
	b, _, _ = strings.Cut(b, "-")
	return strings.EqualFold(a, b)
}

// ytdlpError turns a failed yt-dlp run into a sentence for the user. yt-dlp's own last error
// line goes to the log: it names the video and the problem, nothing private.
func ytdlpError(err error, stderr string) *rpcError {
	msg := ""
	for line := range strings.SplitSeq(stderr, "\n") {
		if strings.HasPrefix(line, "ERROR:") {
			msg = strings.TrimSpace(line)
		}
	}
	var exitErr *exec.ExitError
	if msg == "" && !errors.As(err, &exitErr) {
		logf("yt-dlp could not be started: %v", err)
		return newError(codeInternal, "yt-dlp, which this plugin downloads with, could not be started.")
	}
	logf("yt-dlp failed: %s", msg)

	lower := strings.ToLower(msg)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(lower, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("not a bot"):
		return newError(codeUnavailable, "YouTube wants to check this computer is not a robot. Try again later.")
	case has("confirm your age", "age-restricted", "inappropriate for some users"):
		return newError(codeAccessDenied, "YouTube shows this video only to signed-in adults.")
	case has("private video", "video is private"):
		return newError(codeAccessDenied, "This video is private.")
	case has("members-only", "join this channel", "available to this channel's members"):
		return newError(codeAccessDenied, "This video is only for the channel's members.")
	case has("premieres in", "live event will begin", "is upcoming", "will begin in"):
		return newError(codeAccessDenied, "This video has not started yet.")
	case has("not available in your country", "geo restrict", "blocked it in your country"):
		return newError(codeAccessDenied, "This video is not available in this country.")
	case has("video unavailable", "has been removed", "does not exist", "account associated with this video has been terminated"):
		return newError(codeNotFound, "This video is not on YouTube any more.")
	case has("requested format is not available"):
		return newError(codeUnavailable, "YouTube changed what it offers for this video. Try again.")
	case has("http error 5", "timed out", "unable to download", "connection", "temporary failure", "http error 429"):
		return newError(codeUnavailable, "YouTube is not answering. Try again in a moment.")
	}
	return newError(codeInternal, "yt-dlp could not get this video. It may need an update.")
}

// lineWriter calls a function for each whole line written to it. A write may hold several lines,
// or part of one; a part waits for the rest.
type lineWriter struct {
	fn      func(line string)
	pending []byte
}

func newLineWriter(fn func(line string)) *lineWriter { return &lineWriter{fn: fn} }

// Write is called by one goroutine at a time: exec copies a program's stderr from one.
func (w *lineWriter) Write(p []byte) (int, error) {
	w.pending = append(w.pending, p...)
	for {
		i := bytes.IndexByte(w.pending, '\n')
		if i < 0 {
			break
		}
		w.emit(w.pending[:i])
		w.pending = w.pending[i+1:]
	}
	if len(w.pending) > 64<<10 { // a "line" this long is not one; do not hold it forever
		w.emit(w.pending)
		w.pending = nil
	}
	return len(p), nil
}

// Flush hands over a last line that had no newline.
func (w *lineWriter) Flush() {
	if len(w.pending) > 0 {
		w.emit(w.pending)
		w.pending = nil
	}
}

func (w *lineWriter) emit(b []byte) {
	if line := strings.TrimRight(string(b), "\r"); line != "" {
		w.fn(line)
	}
}

// lastLines keeps the last few lines of yt-dlp's stderr, to explain a failure.
type lastLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *lastLines) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	if len(l.lines) > 20 {
		l.lines = l.lines[1:]
	}
}

func (l *lastLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}
