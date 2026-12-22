package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests run a fake yt-dlp: this test program itself, started with FREEDOM_FAKE_YTDLP=1. It
// answers the way yt-dlp does — a JSON description for --dump-single-json, the file's bytes on
// stdout and progress lines on stderr for --output - — and fails the way yt-dlp does, for a few
// video ids.

func TestMain(m *testing.M) {
	if os.Getenv("FREEDOM_FAKE_YTDLP") == "1" {
		os.Exit(fakeYtdlp(os.Args[1:]))
	}
	os.Exit(m.Run())
}

const fakeAudioSize = 1100

// captionFiles are what the fake YouTube serves at /captions/<name>.
var captionFiles = map[string]string{
	"en":    "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nHello, and welcome.\n",
	"de":    "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nHallo und willkommen.\n",
	"auto":  "\xef\xbb\xbfWEBVTT\n\n00:00:00.000 --> 00:00:02.000\nhello and welcome\n",
	"empty": "",
}

func fakeYtdlp(args []string) int {
	link := args[len(args)-1]
	id := link[strings.Index(link, "v=")+2:]
	fail := func(msg string) int {
		fmt.Fprintln(os.Stderr, "ERROR: [youtube] "+id+": "+msg)
		return 1
	}
	for _, want := range []string{"--ignore-config", "--no-playlist", "--"} {
		if !slices.Contains(args, want) {
			return fail("the source plugin did not pass " + want)
		}
	}
	switch id {
	case "privateVid1":
		return fail("Private video. Sign in if you've been granted access to this video")
	case "goneVideo01":
		return fail("Video unavailable. This video has been removed by the uploader")
	case "botCheck001":
		return fail("Sign in to confirm you’re not a bot. Use --cookies-from-browser or --cookies for the authentication.")
	}

	if slices.Contains(args, "--dump-single-json") {
		c := os.Getenv("FREEDOM_FAKE_CAPTIONS")
		sub := func(name, ext, url string) map[string]any {
			return map[string]any{"name": name, "ext": ext, "url": url}
		}
		info := map[string]any{
			"id": id, "title": "Fake video " + id, "duration": 61.5, "channel": "Fake channel",
			"upload_date": "20261103", "language": "en", "live_status": "not_live",
			"formats": []map[string]any{
				{"format_id": "sb0", "ext": "mhtml", "acodec": "none", "vcodec": "none", "protocol": "mhtml"},
				{"format_id": "251-drc", "ext": "webm", "acodec": "opus", "vcodec": "none", "abr": 46.0, "protocol": "https"},
				{"format_id": "139", "ext": "m4a", "acodec": "mp4a.40.5", "vcodec": "none", "abr": 48.8, "filesize": fakeAudioSize, "protocol": "https"},
				{"format_id": "251", "ext": "webm", "acodec": "opus", "vcodec": "none", "abr": 135.2, "protocol": "https"},
				{"format_id": "18", "ext": "mp4", "acodec": "mp4a.40.2", "vcodec": "avc1.42001E", "filesize": 9000000, "protocol": "https"},
			},
			"subtitles": map[string]any{
				"de":        []any{sub("German", "json3", c+"de.json"), sub("German", "vtt", c+"de")},
				"en":        []any{sub("English", "vtt", c+"en")},
				"live_chat": []any{sub("", "json", c+"chat")},
			},
			"automatic_captions": map[string]any{
				"en-orig": []any{sub("English (Original)", "vtt", c+"auto")},
				"en":      []any{sub("English", "vtt", c+"translated")},
				"fr":      []any{sub("French", "vtt", c+"translated")},
			},
		}
		switch id {
		case "liveVideo01":
			info["live_status"] = "is_live"
		case "emptyCapts1":
			info["subtitles"] = map[string]any{"en": []any{sub("English", "vtt", c+"empty")}}
		}
		_ = json.NewEncoder(os.Stdout).Encode(info)
		return 0
	}

	if i := slices.Index(args, "--format"); i < 0 || args[i+1] != "139" || !slices.Contains(args, "--output") {
		return fail("Requested format is not available")
	}
	audio := bytes.Repeat([]byte("fake-audio "), fakeAudioSize/11)
	fmt.Fprintln(os.Stderr, "[youtube] Extracting URL")
	fmt.Fprintln(os.Stderr, "freedom NA NA NA")
	const parts = 4
	step := len(audio) / parts
	for part := range parts {
		if id == "failMidway1" && part == 2 {
			return fail("unable to download video data: HTTP Error 403: Forbidden")
		}
		_, _ = os.Stdout.Write(audio[part*step : (part+1)*step])
		fmt.Fprintf(os.Stderr, "freedom %d NA %d\n", (part+1)*step, len(audio))
	}
	return 0
}

// sinkServer stands in for the host's sink and records what arrived.
type sinkServer struct {
	*httptest.Server
	mu      sync.Mutex
	body    []byte
	mime    string
	chunked bool
	broken  bool          // the upload stopped part-way
	handled chan struct{} // one value per upload, once it is recorded
}

func newSink(t *testing.T) *sinkServer {
	s := &sinkServer{handled: make(chan struct{}, 64)}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		s.mu.Lock()
		defer func() { s.handled <- struct{}{} }()
		defer s.mu.Unlock()
		s.body, s.mime, s.chunked, s.broken = body, r.Header.Get("Content-Type"), r.ContentLength < 0, err != nil
		if r.Header.Get("Authorization") != "Bearer t" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(s.Close)
	return s
}

// waitForBrokenUpload waits until the sink has seen an upload cut off part-way. The source plugin
// answers as soon as it cuts the upload, so the sink may still be reading when the answer comes.
func (s *sinkServer) waitForBrokenUpload(t *testing.T) (got int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-s.handled:
			s.mu.Lock()
			broken, n := s.broken, len(s.body)
			s.mu.Unlock()
			if broken {
				return n
			}
		case <-deadline:
			t.Fatal("the sink never saw an upload cut off part-way")
		}
	}
}

func (s *sinkServer) spec() map[string]any {
	return map[string]any{"kind": "http", "url": s.URL + "/in/x", "headers": map[string]string{"Authorization": "Bearer t"}, "max_size": 1 << 30}
}

func startWithFakeYtdlp(t *testing.T) *session {
	t.Helper()
	yt := fakeYouTube(t)
	t.Cleanup(yt.Close)
	dl := newYtdlp(os.Args[0])
	dl.env = []string{"FREEDOM_FAKE_YTDLP=1", "FREEDOM_FAKE_CAPTIONS=" + yt.URL + "/captions/"}
	s := startWith(t, yt.URL, dl)
	s.setup("@mkbhd")
	return s
}

func TestCapsWithYtdlp(t *testing.T) {
	s := startWithFakeYtdlp(t)

	// A listing guesses; getItem knows.
	videos := s.page(map[string]any{"parent_id": tabItem("videos"), "limit": 1})
	if caps := videos.Items[0].Caps; !slices.Equal(caps, []string{"stt", "cc"}) {
		t.Fatalf("listed caps = %v", caps)
	}
	it := s.item("v:" + videoID)
	if !slices.Equal(it.Caps, []string{"stt", "cc"}) || *it.DurationMS != 61500 || it.Meta.Language != "en" {
		t.Fatalf("getItem = %+v %+v", it, it.Meta)
	}
	if it := s.item("v:liveVideo01"); !slices.Equal(it.Caps, []string{"cc"}) {
		t.Fatalf("live: caps = %v", it.Caps)
	}
	if it := s.item("v:privateVid1"); len(it.Caps) != 0 {
		t.Fatalf("private: caps = %v", it.Caps)
	}
	if it := s.item("v:botCheck001"); !slices.Equal(it.Caps, []string{"stt", "cc"}) {
		t.Fatalf("YouTube having a bad moment: caps = %v, want the guess", it.Caps)
	}
	if _, err := s.call("getItem", map[string]any{"id": "v:goneVideo01"}); err == nil || err.Code != codeNotFound {
		t.Fatalf("removed: %v", err)
	}
}

func TestDownloadAudio(t *testing.T) {
	s := startWithFakeYtdlp(t)
	sink := newSink(t)

	raw, err := s.call("download", map[string]any{"id": "v:" + videoID, "sink": sink.spec()})
	if err != nil {
		t.Fatal(err)
	}
	var res downloaded
	_ = json.Unmarshal(raw, &res)
	// Named after the title on YouTube's own page, not yt-dlp's: that is the title the user sees.
	if res.FileName != watchTitle+".m4a" || res.Mime != "audio/mp4" || res.Size != fakeAudioSize {
		t.Fatalf("result = %+v", res)
	}
	if len(sink.body) != fakeAudioSize || !bytes.HasPrefix(sink.body, []byte("fake-audio")) || sink.mime != "audio/mp4" || !sink.chunked {
		t.Fatalf("sink got %d bytes, %q, chunked %v", len(sink.body), sink.mime, sink.chunked)
	}

	var kept, reached100 bool
	for _, n := range s.notes {
		var p struct {
			RequestID json.RawMessage `json:"request_id"`
			Percent   *int            `json:"percent"`
			Message   string          `json:"message"`
		}
		_ = json.Unmarshal(n.Params, &p)
		if n.Method != "progress" || string(p.RequestID) != fmt.Sprint(s.id) {
			t.Fatalf("notification %s %s", n.Method, n.Params)
		}
		kept = kept || p.Message != ""
		reached100 = reached100 || (p.Percent != nil && *p.Percent == 100)
	}
	if !kept || !reached100 {
		t.Fatalf("progress: keep-alive %v, 100%% %v", kept, reached100)
	}
}

// watchTitle is the title on the fake YouTube's watch page (testdata/watch).
const watchTitle = "OLED iPad Mini is The Most Apple Product They've Ever Appled"

// A file is named after its row: the title as listed, in the source's title language. yt-dlp gives
// the video's original title, which YouTube may have translated for the listing.
func TestDownloadIsNamedAsListed(t *testing.T) {
	s := startWithFakeYtdlp(t)
	raw, err := s.call("getItems", map[string]any{"parent_id": tabItem("videos")})
	if err != nil {
		t.Fatal(err)
	}
	var page itemPage
	_ = json.Unmarshal(raw, &page)
	if len(page.Items) == 0 {
		t.Fatal("no videos listed")
	}
	listed := page.Items[0]

	sink := newSink(t)
	raw, err = s.call("download", map[string]any{"id": listed.ID, "sink": sink.spec()})
	if err != nil {
		t.Fatal(err)
	}
	var res downloaded
	_ = json.Unmarshal(raw, &res)
	if res.FileName != listed.Label+".m4a" {
		t.Fatalf("file name %q, want the listed title %q", res.FileName, listed.Label)
	}
}

func TestDownloadCaptions(t *testing.T) {
	s := startWithFakeYtdlp(t)
	sink := newSink(t)

	raw, err := s.call("getCaptions", map[string]any{"id": "v:" + videoID})
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Tracks []captionTrack }
	_ = json.Unmarshal(raw, &got)
	var trackIDs []string
	for _, tr := range got.Tracks {
		trackIDs = append(trackIDs, tr.ID)
	}
	// The channel's own captions, its language first; then the automatic captions of the speech.
	// No live chat, no machine translations.
	if !slices.Equal(trackIDs, []string{"sub:en", "sub:de", "auto:en"}) {
		t.Fatalf("tracks = %v", trackIDs)
	}
	if a := got.Tracks[2]; !a.Generated || *a.Language != "en" || a.Label != "English (automatic)" || a.Format != "vtt" {
		t.Fatalf("automatic track = %+v", a)
	}

	for track, want := range map[string]struct{ name, text string }{
		"sub:en":  {watchTitle + ".en.vtt", "Hello, and welcome."},
		"sub:de":  {watchTitle + ".de.vtt", "Hallo"},
		"auto:en": {watchTitle + ".en.auto.vtt", "hello and welcome"},
	} {
		raw, err := s.call("download", map[string]any{"id": "v:" + videoID, "track": track, "sink": sink.spec()})
		if err != nil {
			t.Fatalf("%s: %v", track, err)
		}
		var res downloaded
		_ = json.Unmarshal(raw, &res)
		if res.FileName != want.name || res.Mime != "text/vtt" || res.Size != int64(len(sink.body)) ||
			!bytes.HasPrefix(sink.body, []byte("WEBVTT")) || !bytes.Contains(sink.body, []byte(want.text)) || sink.chunked {
			t.Fatalf("%s: result %+v, sink got %q", track, res, sink.body)
		}
	}

	if _, err := s.call("download", map[string]any{"id": "v:" + videoID, "track": "sub:xx", "sink": sink.spec()}); err == nil || err.Code != codeNotFound {
		t.Fatalf("unknown track: %v", err)
	}
	if _, err := s.call("download", map[string]any{"id": "v:emptyCapts1", "track": "sub:en", "sink": sink.spec()}); err == nil || err.Code != codeUnavailable {
		t.Fatalf("empty captions: %v", err)
	}
}

func TestDownloadFailures(t *testing.T) {
	s := startWithFakeYtdlp(t)
	sink := newSink(t)

	for id, want := range map[string]int{
		"v:privateVid1":   codeAccessDenied,
		"v:goneVideo01":   codeNotFound,
		"v:botCheck001":   codeUnavailable,
		"v:liveVideo01":   codeAccessDenied,
		tabItem("videos"): codeInvalidParams,
	} {
		if _, err := s.call("download", map[string]any{"id": id, "sink": sink.spec()}); err == nil || err.Code != want {
			t.Errorf("%s: err = %v, want code %d", id, err, want)
		}
	}

	// yt-dlp fails half-way: the upload is cut off, so the host cannot take half a file for a
	// whole one, and the answer says what went wrong.
	_, err := s.call("download", map[string]any{"id": "v:failMidway1", "sink": sink.spec()})
	if err == nil || err.Code != codeUnavailable {
		t.Fatalf("failed half-way: %v", err)
	}
	if n := sink.waitForBrokenUpload(t); n >= fakeAudioSize {
		t.Fatalf("the sink got %d bytes of a cut-off upload; want fewer than %d", n, fakeAudioSize)
	}

	small := sink.spec()
	small["max_size"] = 100
	if _, err := s.call("download", map[string]any{"id": "v:" + videoID, "sink": small}); err == nil || err.Code != codeAccessDenied {
		t.Fatalf("larger than the sink takes: %v", err)
	}
}

func TestPickAudio(t *testing.T) {
	f := func(id, ext string, abr float64, note string) ytFormat {
		return ytFormat{FormatID: id, Ext: ext, ACodec: "opus", VCodec: "none", ABR: abr, Protocol: "https", FormatNote: note}
	}
	tests := []struct {
		name    string
		formats []ytFormat
		want    string
	}{
		{"smallest good enough", []ytFormat{f("251", "webm", 130, ""), f("139", "m4a", 48, ""), f("249", "webm", 50, "")}, "139"},
		{"m4a on a tie", []ytFormat{f("250", "webm", 48, ""), f("139", "m4a", 48, "")}, "139"},
		{"only thin ones: the best of them", []ytFormat{f("a", "webm", 20, ""), f("b", "webm", 32, "")}, "b"},
		{"no DRC copy", []ytFormat{f("139-drc", "m4a", 48, ""), f("140", "m4a", 129, "")}, "140"},
		{"the original language", []ytFormat{f("139-0", "m4a", 48, "German"), f("139-1", "m4a", 48, "English original (default)")}, "139-1"},
		{"no fragmented streams", []ytFormat{{FormatID: "hls", ACodec: "mp4a", VCodec: "none", ABR: 48, Protocol: "m3u8_native"}, f("251", "webm", 130, "")}, "251"},
		{"no audio-only: the smallest with sound", []ytFormat{
			{FormatID: "22", ACodec: "mp4a", VCodec: "avc1", Filesize: 900, Protocol: "https"},
			{FormatID: "18", ACodec: "mp4a", VCodec: "avc1", Filesize: 300, Protocol: "https"},
			{FormatID: "137", ACodec: "none", VCodec: "avc1", Filesize: 10, Protocol: "https"},
		}, "18"},
	}
	for _, tt := range tests {
		got, ok := pickAudio(&ytInfo{Formats: tt.formats})
		if !ok || got.FormatID != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, got.FormatID, tt.want)
		}
	}
	if _, ok := pickAudio(&ytInfo{Formats: []ytFormat{{FormatID: "sb0", ACodec: "none", VCodec: "none", Protocol: "mhtml"}}}); ok {
		t.Error("picked a format with no sound")
	}
}

func TestParseProgress(t *testing.T) {
	for line, want := range map[string]int{
		"freedom 500 1000 NA":   50,
		"freedom 500 NA 2000":   25,
		"freedom 1000 1000 NA":  100,
		"freedom NA NA NA":      0,
		"freedom 50.0 NA 200.0": 25,
	} {
		if got, ok := parseProgress(line); !ok || got != want {
			t.Errorf("%q: %d, %v", line, got, ok)
		}
	}
	for _, line := range []string{"[youtube] Extracting URL", "ERROR: freedom 1 2 3", "freedom 1 2"} {
		if _, ok := parseProgress(line); ok {
			t.Errorf("%q read as progress", line)
		}
	}
}

func TestYtdlpErrors(t *testing.T) {
	exit := &fakeExitErr{}
	for line, want := range map[string]int{
		"ERROR: [youtube] x: Sign in to confirm you’re not a bot":                          codeUnavailable,
		"ERROR: [youtube] x: Sign in to confirm your age. This video may be inappropriate": codeAccessDenied,
		"ERROR: [youtube] x: Join this channel to get access to members-only content":      codeAccessDenied,
		"ERROR: [youtube] x: Premieres in 2 hours":                                         codeAccessDenied,
		"ERROR: [youtube] x: Video unavailable":                                            codeNotFound,
		"ERROR: [youtube] x: Requested format is not available":                            codeUnavailable,
		"ERROR: unable to download video data: HTTP Error 503":                             codeUnavailable,
		"ERROR: something nobody has seen before":                                          codeInternal,
	} {
		if got := ytdlpError(exit, "[youtube] x: Downloading webpage\n"+line+"\n"); got.Code != want {
			t.Errorf("%q: code %d, want %d", line, got.Code, want)
		}
	}
}

func TestLineWriterJoinsSplitLines(t *testing.T) {
	var got []string
	w := newLineWriter(func(line string) { got = append(got, line) })
	for _, part := range []string{"freedom 1 2 NA\nERR", "OR: [youtube] x: Private", " video\r\n\nlast"} {
		_, _ = w.Write([]byte(part))
	}
	w.Flush()
	if want := []string{"freedom 1 2 NA", "ERROR: [youtube] x: Private video", "last"}; !slices.Equal(got, want) {
		t.Fatalf("lines = %q", got)
	}
}

type fakeExitErr struct{}

func (*fakeExitErr) Error() string { return "exit status 1" }

func TestJSRuntimeIsPassedOn(t *testing.T) {
	y := newYtdlp("yt-dlp")
	if slices.Contains(y.args(), "--js-runtimes") {
		t.Fatal("named a runtime without one")
	}
	y.js = "deno:/opt/source-types/youtube/deno"
	args := y.args("--", "x")
	if i := slices.Index(args, "--js-runtimes"); i < 0 || args[i+1] != "deno:/opt/source-types/youtube/deno" || args[len(args)-1] != "x" {
		t.Fatalf("args = %v", args)
	}
}

// A video dubbed into English has automatic captions for each voice. Both are offered, the original
// speech first, in the same order every time: the host lists tracks with one call and downloads
// one by id with the next.
func TestDubbedVideoCaptions(t *testing.T) {
	vtt := func(name string) []ytSub { return []ytSub{{Ext: "vtt", URL: "https://x/" + name, Name: name}} }
	info := &ytInfo{
		Language: "en", // yt-dlp names the default audio, which is the dub
		Formats: []ytFormat{
			{FormatID: "1", ACodec: "opus", VCodec: "none", Protocol: "https", Language: "en-US", FormatNote: "English (US) (default), low"},
			{FormatID: "2", ACodec: "opus", VCodec: "none", Protocol: "https", Language: "ru", FormatNote: "Russian original, low"},
		},
		AutomaticCaptions: map[string][]ytSub{
			"en-orig": vtt("English (Original)"),
			"ru-orig": vtt("Russian (Original)"),
			"de":      vtt("German"), // a machine translation: left out
		},
	}
	if got := spokenLanguage(info); got != "ru" {
		t.Fatalf("spoken language = %q, want ru", got)
	}
	for range 50 {
		tracks := captionTracks(info)
		if len(tracks) != 2 || tracks[0].ID != "auto:ru" || tracks[1].ID != "auto:en" {
			t.Fatalf("tracks = %+v", tracks)
		}
		if tracks[0].Label != "Russian (automatic)" || tracks[1].Label != "English (automatic, of the dub)" {
			t.Fatalf("labels = %q, %q", tracks[0].Label, tracks[1].Label)
		}
	}
}
