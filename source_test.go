package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const (
	channelID  = "UCBJycsmduvYEL83R_U4JriQ"
	showListID = "PLBsP89CPrMeNIuvr9j3_EQaMwaNJ6rhuQ"
	videoID    = "g6Die8gVFn0"
)

// fakeYouTube answers the source plugin's calls from the fixtures in testdata. A continuation token
// it does not know gets 503, so tests see what happens when YouTube fails half-way.
func fakeYouTube(t *testing.T) *httptest.Server {
	t.Helper()
	raw := func(name string) []byte {
		f, err := os.Open(filepath.Join("testdata", name+".json.gz"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		z, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(z)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	tabs := extractTabs(fixture(t, "channel"))
	byParams := map[string]string{"": "channel"}
	for _, name := range []string{"videos", "shorts", "shows", "playlists"} {
		byParams[tabs[name].params] = name
	}
	continuations := map[string]string{
		extract(fixture(t, "videos")).next:   "videos_more",
		extract(fixture(t, "playlist")).next: "playlist_more",
	}
	searchContinuations := map[string]string{
		extract(fixture(t, "search_results")).next: "search_results_more",
	}

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if text, ok := captionFiles[strings.TrimPrefix(r.URL.Path, "/captions/")]; ok {
				_, _ = io.WriteString(w, text)
				return
			}
			http.NotFound(w, r)
			return
		}
		var body struct {
			URL          string `json:"url"`
			BrowseID     string `json:"browseId"`
			Params       string `json:"params"`
			Query        string `json:"query"`
			Continuation string `json:"continuation"`
			VideoID      string `json:"videoId"`
			Context      struct {
				Client struct{ ClientName string }
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Method != http.MethodPost || body.Context.Client.ClientName != "WEB" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		name := ""
		switch r.URL.Path {
		case "/youtubei/v1/navigation/resolve_url":
			if body.URL == "https://www.youtube.com/@mkbhd" {
				_, _ = io.WriteString(w, `{"endpoint":{"browseEndpoint":{"browseId":"`+channelID+`"}}}`)
				return
			}
		case "/youtubei/v1/browse":
			switch {
			case body.Continuation != "":
				if name = continuations[body.Continuation]; name == "" {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
			case body.BrowseID == channelID && body.Query != "":
				name = "search"
			case body.BrowseID == channelID:
				name = byParams[body.Params]
			case body.BrowseID == "VL"+showListID:
				name = "playlist"
			default:
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
		case "/youtubei/v1/search":
			switch {
			case body.Continuation != "":
				if name = searchContinuations[body.Continuation]; name == "" {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
			case body.Query == "postgres internals" && body.Params == "":
				name = "search_results"
			case body.Query == "filtered query" && body.Params == "EgIQAQ==":
				name = "search_results"
			default:
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
		case "/youtubei/v1/next":
			// Every video has the same watch page, except one that was removed.
			name = "watch"
			if body.VideoID == "aaaaaaaaaaa" {
				name = "watch_missing"
			}
		}
		if name == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(raw(name))
	}))
}

// session runs the source plugin on pipes, as the host does, and speaks to it one line at a time.
type session struct {
	t     *testing.T
	in    *io.PipeWriter
	out   *bufio.Scanner
	id    int
	notes []wireMessage // notifications seen on the way to answers
}

func start(t *testing.T, base string) *session {
	return startWith(t, base, nil)
}

// startWith runs the source plugin with yt-dlp, or without it if dl is nil.
func startWith(t *testing.T, base string, dl *ytdlp) *session {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	yt := newInnertube()
	yt.base = base
	s := newSource(yt, dl)
	c := newConn(inR, outW, s.handle)
	s.host = c
	go func() {
		_ = c.serve(context.Background())
		outW.Close()
	}()
	t.Cleanup(func() { inW.Close() })
	out := bufio.NewScanner(outR)
	out.Buffer(make([]byte, 64*1024), maxMessage+1)
	return &session{t: t, in: inW, out: out}
}

// call sends a request and returns its answer, skipping notifications on the way.
func (s *session) call(method string, params any) (json.RawMessage, *rpcError) {
	s.t.Helper()
	s.id++
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method, "params": params})
	if _, err := s.in.Write(append(line, '\n')); err != nil {
		s.t.Fatal(err)
	}
	for s.out.Scan() {
		var msg wireMessage
		if err := json.Unmarshal(s.out.Bytes(), &msg); err != nil {
			s.t.Fatalf("not JSON on stdout: %s", s.out.Text())
		}
		if msg.Method != "" {
			s.notes = append(s.notes, msg)
			continue
		}
		return msg.Result, msg.Error
	}
	s.t.Fatal("the source stopped answering")
	return nil, nil
}

func (s *session) setup(addr string) {
	s.t.Helper()
	if _, err := s.call("getSourceTypeInfo", map[string]any{"protocol": "1.0"}); err != nil {
		s.t.Fatal(err)
	}
	raw, err := s.call("setOptions", map[string]any{"url": addr})
	if err != nil {
		s.t.Fatal(err)
	}
	var st status
	_ = json.Unmarshal(raw, &st)
	if st.Status != statusReady {
		s.t.Fatalf("status = %+v", st)
	}
}

func (s *session) page(params map[string]any) itemPage {
	s.t.Helper()
	raw, err := s.call("getItems", params)
	if err != nil {
		s.t.Fatalf("getItems %v: %v", params, err)
	}
	var p itemPage
	if err := json.Unmarshal(raw, &p); err != nil {
		s.t.Fatal(err)
	}
	return p
}

func (s *session) item(id string) item {
	s.t.Helper()
	raw, err := s.call("getItem", map[string]any{"id": id})
	if err != nil {
		s.t.Fatalf("getItem %s: %v", id, err)
	}
	var it item
	_ = json.Unmarshal(raw, &it)
	return it
}

func ids(items []item) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

// tabItem is the item id of one of the fake channel's tabs.
func tabItem(name string) string { return tabID(channelID, name) }

func TestInfo(t *testing.T) {
	s := start(t, "http://127.0.0.1:1")
	raw, err := s.call("getSourceTypeInfo", map[string]any{"protocol": "1.0"})
	if err != nil {
		t.Fatal(err)
	}
	var got sourceTypeInfo
	_ = json.Unmarshal(raw, &got)
	if got.About.ID != "freedom.youtube" || got.Versions.Protocol != "1.0" || len(got.Options) != 2 || got.Options[0].Name != "url" || !got.Options[0].Required ||
		got.Options[1].Name != "language" || got.Options[1].Type != "select" || got.Options[1].Value != defaultLanguage || len(got.Options[1].Choices) < 10 {
		t.Fatalf("info = %+v", got)
	}
	raw, _ = s.call("ping", nil)
	if !strings.Contains(string(raw), statusNotConfigured) {
		t.Fatalf("ping before setup = %s", raw)
	}
}

func TestSetOptionsChecksTheAddress(t *testing.T) {
	yt := fakeYouTube(t)
	defer yt.Close()
	s := start(t, yt.URL)

	if _, err := s.call("getItems", map[string]any{"parent_id": nil}); err == nil || err.Code != codeNotConfigured {
		t.Fatalf("before setup: %v", err)
	}
	for addr, want := range map[string]string{
		"":                                "Paste the address",
		"https://vimeo.com/1":             "not the address",
		"https://www.youtube.com/@nobody": "no channel, playlist or video",
		"https://youtu.be/aaaaaaaaaaa":    "no channel, playlist or video",
		"https://www.youtube.com/playlist?list=PLnotarealplaylist00": "no channel, playlist or video",
	} {
		_, err := s.call("setOptions", map[string]any{"url": addr})
		if err == nil || err.Code != codeInvalidParams {
			t.Fatalf("%q: err = %v", addr, err)
		}
		fields, _ := err.Data.(map[string]any)["fields"].(map[string]any)
		if msg, _ := fields["url"].(string); !strings.Contains(msg, want) {
			t.Errorf("%q: message %q, want %q", addr, msg, want)
		}
	}
}

func TestSetOptionsWhenYouTubeIsDown(t *testing.T) {
	yt := fakeYouTube(t)
	yt.Close() // nothing answers
	s := start(t, yt.URL)
	raw, err := s.call("setOptions", map[string]any{"url": "https://www.youtube.com/@mkbhd"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), statusUnavailable) {
		t.Fatalf("setOptions = %s", raw)
	}
	if _, err := s.call("getItems", map[string]any{"parent_id": nil}); err == nil || err.Code != codeUnavailable {
		t.Fatalf("getItems: %v", err)
	}
}

func TestBrowseChannel(t *testing.T) {
	yt := fakeYouTube(t)
	defer yt.Close()
	s := start(t, yt.URL)
	s.setup("https://www.youtube.com/@mkbhd")

	top := s.page(map[string]any{"parent_id": nil})
	if got := ids(top.Items); !slices.Equal(got, []string{tabItem("videos"), tabItem("shorts"), tabItem("shows"), tabItem("playlists")}) || top.NextCursor != nil {
		t.Fatalf("top = %v", got)
	}

	// Two YouTube pages of videos fill the host's page; the third fails, so the host is told
	// where to carry on.
	videos := s.page(map[string]any{"parent_id": tabItem("videos")})
	if len(videos.Items) != 60 || videos.NextCursor == nil {
		t.Fatalf("videos: %d items, next %v", len(videos.Items), videos.NextCursor)
	}
	v := videos.Items[0]
	if v.ID != "v:"+videoID || *v.ParentID != tabItem("videos") || v.Type != typeFile || v.DurationMS == nil || *v.DurationMS != 780000 {
		t.Fatalf("first video = %+v", v)
	}

	// A small page size walks the same videos, in the same order, with nothing twice.
	var walked []string
	var cursor *string
	for range 20 {
		raw, err := s.call("getItems", map[string]any{"parent_id": tabItem("videos"), "limit": 7, "cursor": cursor})
		if err != nil {
			if err.Code != codeUnavailable {
				t.Fatal(err)
			}
			break // the fake's third page
		}
		var p itemPage
		_ = json.Unmarshal(raw, &p)
		if len(p.Items) > 7 {
			t.Fatalf("%d items for limit 7", len(p.Items))
		}
		walked = append(walked, ids(p.Items)...)
		if cursor = p.NextCursor; cursor == nil {
			break
		}
	}
	if !slices.Equal(walked, ids(videos.Items)) {
		t.Fatalf("walked %d videos, want the same 60:\n%v", len(walked), walked)
	}

	shorts := s.page(map[string]any{"parent_id": tabItem("shorts"), "limit": 1000})
	if len(shorts.Items) != 48 || shorts.Items[0].ID != "v:ai1gIWacf0I" || *shorts.Items[0].ParentID != tabItem("shorts") {
		t.Fatalf("shorts: %d, first %+v", len(shorts.Items), shorts.Items[0])
	}

	shows := s.page(map[string]any{"parent_id": tabItem("shows")})
	if len(shows.Items) != 8 || shows.Items[0].ID != "show:"+showListID || shows.Items[0].Type != typeFolder || *shows.Items[0].ItemsCount != 5 {
		t.Fatalf("shows: %+v", shows.Items)
	}
	episodes := s.page(map[string]any{"parent_id": "show:" + showListID})
	if len(episodes.Items) != 5 || episodes.NextCursor != nil || *episodes.Items[0].ParentID != "show:"+showListID {
		t.Fatalf("episodes: %d items, next %v", len(episodes.Items), episodes.NextCursor)
	}

	playlists := s.page(map[string]any{"parent_id": tabItem("playlists")})
	if len(playlists.Items) != 23 || playlists.Items[0].ID != "pl:"+showListID || *playlists.Items[0].ParentID != tabItem("playlists") {
		t.Fatalf("playlists: %+v", playlists.Items[:2])
	}
	inList := s.page(map[string]any{"parent_id": "pl:" + showListID})
	if len(inList.Items) != 5 || *inList.Items[0].ParentID != "pl:"+showListID {
		t.Fatalf("playlist: %+v", inList)
	}

	// Ids are unique across channels: another channel's tab is not this one's.
	for _, id := range []string{"videos", tabID("UCaaaaaaaaaaaaaaaaaaaaaa", "videos")} {
		if _, err := s.call("getItems", map[string]any{"parent_id": id}); err == nil || err.Code != codeNotFound {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if _, err := s.call("getItems", map[string]any{"parent_id": "nonsense"}); err == nil || err.Code != codeNotFound {
		t.Fatalf("unknown folder: %v", err)
	}
	if _, err := s.call("getItems", map[string]any{"parent_id": tabItem("videos"), "cursor": "x"}); err == nil || err.Code != codeInvalidParams {
		t.Fatalf("bad cursor: %v", err)
	}
}

func TestGetItem(t *testing.T) {
	yt := fakeYouTube(t)
	defer yt.Close()
	s := start(t, yt.URL)
	s.setup("https://www.youtube.com/channel/" + channelID)

	// Before any listing, a video is one of the channel's videos, with no duration known.
	it := s.item("v:" + videoID)
	if *it.ParentID != tabItem("videos") || it.DurationMS != nil || it.Meta == nil || it.Meta.Author != "Marques Brownlee" ||
		it.Meta.PublishedAt != "2026-11-03T00:00:00Z" || it.Meta.Description == "" {
		t.Fatalf("video = %+v %+v", it, it.Meta)
	}

	// After a listing, it says where it was listed, and how long it is.
	s.page(map[string]any{"parent_id": "show:" + showListID})
	if it = s.item("v:ifI_fwg55k8"); *it.ParentID != "show:"+showListID || it.DurationMS == nil {
		t.Fatalf("episode = %+v", it)
	}
	s.page(map[string]any{"parent_id": tabItem("videos"), "limit": 1})
	if it = s.item("v:" + videoID); it.DurationMS == nil || *it.DurationMS != 780000 {
		t.Fatalf("after listing = %+v", it)
	}

	if f := s.item(tabItem("shows")); f.Type != typeFolder || f.Label != "Shows" || f.ParentID != nil {
		t.Fatalf("tab = %+v", f)
	}
	// A playlist not listed yet is looked up on YouTube.
	if f := s.item("pl:" + showListID); f.Label != "Retro Tech S2" || *f.ParentID != tabItem("playlists") {
		t.Fatalf("playlist = %+v", f)
	}
	for _, id := range []string{"v:aaaaaaaaaaa", "v:bad", "pl:PLnotarealplaylist00", "nonsense"} {
		if _, err := s.call("getItem", map[string]any{"id": id}); err == nil || err.Code != codeNotFound {
			t.Errorf("%s: %v", id, err)
		}
	}
}

func TestSearchChannel(t *testing.T) {
	yt := fakeYouTube(t)
	defer yt.Close()
	s := start(t, yt.URL)
	s.setup("@mkbhd")

	s.page(map[string]any{"parent_id": tabItem("shorts"), "limit": 1000})
	raw, err := s.call("search", map[string]any{"query": "iphone", "limit": 5})
	if err != nil {
		t.Fatal(err)
	}
	var p itemPage
	_ = json.Unmarshal(raw, &p)
	if len(p.Items) != 5 || p.NextCursor == nil || p.Items[0].ID != "v:Od6M0AXpcxQ" || *p.Items[0].ParentID != tabItem("videos") || p.Items[0].DurationMS == nil {
		t.Fatalf("search = %+v", p)
	}
	raw, _ = s.call("search", map[string]any{"query": "  "})
	if !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("empty query = %s", raw)
	}
}

func TestSearchURLSource(t *testing.T) {
	yt := fakeYouTube(t)
	defer yt.Close()
	s := start(t, yt.URL)
	s.setup("https://www.youtube.com/results?search_query=postgres+internals")

	// A general search page has lots of cards; only its videos and Shorts are this source's items.
	top := s.page(map[string]any{"parent_id": nil, "limit": 40})
	if len(top.Items) != 40 || top.NextCursor == nil {
		t.Fatalf("top = %d items, next %v", len(top.Items), top.NextCursor)
	}
	for _, it := range top.Items {
		if !strings.HasPrefix(it.ID, "v:") || it.ParentID != nil || it.Type != typeFile || len(it.Caps) != 0 {
			t.Fatalf("item = %+v", it)
		}
	}
	if top.Items[0].ID != "v:Q56kljmIN14" || top.Items[0].DurationMS == nil {
		t.Fatalf("first = %+v", top.Items[0])
	}

	// The next page uses the search endpoint for its continuation, not browse.
	next := s.page(map[string]any{"parent_id": nil, "limit": 5, "cursor": *top.NextCursor})
	if len(next.Items) != 5 || next.NextCursor == nil {
		t.Fatalf("next = %d items, next %v", len(next.Items), next.NextCursor)
	}
	for _, it := range next.Items {
		if !strings.HasPrefix(it.ID, "v:") || it.ParentID != nil || it.Type != typeFile {
			t.Fatalf("next item = %+v", it)
		}
	}
	if next.Items[0].ID == top.Items[0].ID {
		t.Fatalf("continuation returned the first page again: %+v", next.Items[0])
	}

	if it := s.item(top.Items[0].ID); it.ParentID != nil || it.Meta == nil || it.Meta.Title == "" {
		t.Fatalf("video = %+v %+v", it, it.Meta)
	}

	// Searching within a search source matches the titles of its results.
	raw, err := s.call("search", map[string]any{"query": "MVCC", "limit": 10})
	if err != nil {
		t.Fatal(err)
	}
	var found itemPage
	_ = json.Unmarshal(raw, &found)
	if len(found.Items) == 0 {
		t.Fatalf("search = %+v", found)
	}
	for _, it := range found.Items {
		if !strings.Contains(strings.ToLower(it.Label), "mvcc") || it.ParentID != nil {
			t.Fatalf("search item = %+v", it)
		}
	}

	if _, err := s.call("getItems", map[string]any{"parent_id": "pl:" + showListID}); err == nil || err.Code != codeNotFound {
		t.Fatalf("a search source has no folders: %v", err)
	}
}

func TestSearchURLFilters(t *testing.T) {
	yt := fakeYouTube(t)
	defer yt.Close()
	s := start(t, yt.URL)
	s.setup("https://www.youtube.com/results?search_query=filtered+query&sp=EgIQAQ%3D%3D")

	top := s.page(map[string]any{"parent_id": nil, "limit": 1})
	if len(top.Items) != 1 || top.Items[0].ID != "v:Q56kljmIN14" {
		t.Fatalf("top = %+v", top)
	}
}

func TestSearchSourceDoesNotNeedLookup(t *testing.T) {
	s := start(t, "http://127.0.0.1:1")
	raw, err := s.call("setOptions", map[string]any{"url": "https://www.youtube.com/results?search_query=postgres+internals"})
	if err != nil || !strings.Contains(string(raw), statusReady) {
		t.Fatalf("setOptions = %s, %v", raw, err)
	}
	if _, err := s.call("getItems", map[string]any{"parent_id": nil}); err == nil || err.Code != codeUnavailable {
		t.Fatalf("getItems: %v", err)
	}
}

func TestVideoSource(t *testing.T) {
	yt := fakeYouTube(t)
	defer yt.Close()
	s := start(t, yt.URL)
	s.setup("https://youtu.be/" + videoID)

	top := s.page(map[string]any{"parent_id": nil})
	if len(top.Items) != 1 || top.Items[0].ID != "v:"+videoID || top.Items[0].ParentID != nil || top.Items[0].Label == "" {
		t.Fatalf("top = %+v", top)
	}
	if it := s.item("v:" + videoID); it.ParentID != nil {
		t.Fatalf("parent = %q", *it.ParentID)
	}
	raw, _ := s.call("search", map[string]any{"query": "ipad"})
	if !strings.Contains(string(raw), videoID) {
		t.Fatalf("search = %s", raw)
	}
	raw, _ = s.call("search", map[string]any{"query": "toaster"})
	if strings.Contains(string(raw), videoID) {
		t.Fatalf("search = %s", raw)
	}
	if _, err := s.call("getItems", map[string]any{"parent_id": tabItem("videos")}); err == nil || err.Code != codeNotFound {
		t.Fatalf("a video source has no tabs: %v", err)
	}
}

func TestPlaylistSource(t *testing.T) {
	yt := fakeYouTube(t)
	defer yt.Close()
	s := start(t, yt.URL)
	s.setup("https://www.youtube.com/playlist?list=" + showListID)

	top := s.page(map[string]any{"parent_id": nil})
	if len(top.Items) != 5 || top.NextCursor != nil || top.Items[0].ParentID != nil {
		t.Fatalf("top = %+v", top)
	}
	raw, _ := s.call("search", map[string]any{"query": "ROBOTS"})
	var p itemPage
	_ = json.Unmarshal(raw, &p)
	if len(p.Items) != 1 || p.Items[0].Label != "Retro Tech: Robots" {
		t.Fatalf("search = %+v", p)
	}
}

func TestWithoutYtdlpNothingCanBeImported(t *testing.T) {
	yt := fakeYouTube(t)
	defer yt.Close()
	s := start(t, yt.URL)
	s.setup("@mkbhd")

	videos := s.page(map[string]any{"parent_id": tabItem("videos"), "limit": 1})
	if caps := videos.Items[0].Caps; len(caps) != 0 {
		t.Fatalf("caps = %v; without yt-dlp, videos cannot be imported", caps)
	}
	raw, err := s.call("getCaptions", map[string]any{"id": "v:" + videoID})
	if err != nil || string(raw) != `{"tracks":[]}` {
		t.Fatalf("getCaptions = %s, %v", raw, err)
	}

	sink := map[string]any{"kind": "http", "url": "http://127.0.0.1:9/in/x", "headers": map[string]string{}, "max_size": 1 << 20}
	if _, err := s.call("download", map[string]any{"id": "v:" + videoID, "sink": sink}); err == nil || err.Code != codeAccessDenied || !strings.Contains(err.Message, "yt-dlp") {
		t.Fatalf("download: %v", err)
	}
	if it := s.item("v:" + videoID); len(it.Caps) != 0 {
		t.Fatalf("getItem caps = %v", it.Caps)
	}
	if _, err := s.call("download", map[string]any{"id": tabItem("videos"), "sink": sink}); err == nil || err.Code != codeInvalidParams {
		t.Fatalf("download a folder: %v", err)
	}
	remote := map[string]any{"kind": "http", "url": "http://example.com/in/x", "max_size": 100}
	if _, err := s.call("download", map[string]any{"id": "v:" + videoID, "sink": remote}); err == nil || err.Code != codeInvalidParams {
		t.Fatalf("sink off this computer: %v", err)
	}
}

// languageSeen sits in front of the fake YouTube and keeps the language each request asked for.
func languageSeen(t *testing.T, yt *httptest.Server) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Context struct {
				Client struct {
					HL string `json:"hl"`
				} `json:"client"`
			} `json:"context"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		seen = append(seen, body.Context.Client.HL)
		mu.Unlock()
		resp, err := http.Post(yt.URL+r.URL.String(), "application/json", bytes.NewReader(raw))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

func TestTitleLanguage(t *testing.T) {
	yt := fakeYouTube(t)
	defer yt.Close()

	// A source saved before the option existed has no language: English, as before.
	front, seen := languageSeen(t, yt)
	s := start(t, front.URL)
	if _, err := s.call("setOptions", map[string]any{"url": "https://www.youtube.com/@mkbhd"}); err != nil {
		t.Fatal(err)
	}
	if got := seen(); len(got) == 0 || slices.ContainsFunc(got, func(hl string) bool { return hl != "en" }) {
		t.Fatalf("languages asked for = %v, want only en", got)
	}

	// Russian: every page, from the first lookup on, is asked for in Russian.
	front, seen = languageSeen(t, yt)
	s = start(t, front.URL)
	if _, err := s.call("setOptions", map[string]any{"url": "https://www.youtube.com/@mkbhd", "language": "ru"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.call("getItems", map[string]any{"parent_id": tabItem("videos")}); err != nil {
		t.Fatal(err)
	}
	if got := seen(); len(got) < 2 || slices.ContainsFunc(got, func(hl string) bool { return hl != "ru" }) {
		t.Fatalf("languages asked for = %v, want only ru", got)
	}

	// A language not on the list is the form's mistake, on the language field.
	_, err := s.call("setOptions", map[string]any{"url": "https://www.youtube.com/@mkbhd", "language": "klingon"})
	if err == nil || err.Code != codeInvalidParams {
		t.Fatalf("unknown language: %v", err)
	}
	if fields, _ := err.Data.(map[string]any)["fields"].(map[string]any); fields["language"] == nil {
		t.Fatalf("error not on the language field: %+v", err.Data)
	}
}
