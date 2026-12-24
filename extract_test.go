package main

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The fixtures in testdata are real answers from YouTube (a channel with videos, Shorts, shows and
// playlists), with tracking fields removed. When YouTube changes shape and the source plugin breaks,
// save the new answer here first, then fix extract.go until the tests pass.

func fixture(t testing.TB, name string) map[string]any {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name+".json.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var page map[string]any
	if err := json.NewDecoder(z).Decode(&page); err != nil {
		t.Fatal(err)
	}
	return page
}

func TestParseAddress(t *testing.T) {
	tests := []struct {
		in      string
		kind    targetKind
		id      string
		query   string
		sp      string
		resolve string
	}{
		{in: "https://www.youtube.com/@mkbhd", resolve: "https://www.youtube.com/@mkbhd"},
		{in: "youtube.com/@mkbhd/videos", resolve: "https://www.youtube.com/@mkbhd"},
		{in: "@mkbhd", resolve: "https://www.youtube.com/@mkbhd"},
		{in: "  https://m.youtube.com/@mkbhd?si=x  ", resolve: "https://www.youtube.com/@mkbhd"},
		{in: "https://www.youtube.com/c/mkbhd", resolve: "https://www.youtube.com/c/mkbhd"},
		{in: "https://www.youtube.com/user/marquesbrownlee", resolve: "https://www.youtube.com/user/marquesbrownlee"},
		{in: "https://www.youtube.com/channel/UCBJycsmduvYEL83R_U4JriQ", kind: kindChannel, id: "UCBJycsmduvYEL83R_U4JriQ"},
		{in: "https://www.youtube.com/channel/UCBJycsmduvYEL83R_U4JriQ/shorts", kind: kindChannel, id: "UCBJycsmduvYEL83R_U4JriQ"},
		{in: "https://www.youtube.com/watch?v=g6Die8gVFn0", kind: kindVideo, id: "g6Die8gVFn0"},
		{in: "https://www.youtube.com/watch?v=g6Die8gVFn0&list=PLBsP89CPrMeNIuvr9j3_EQaMwaNJ6rhuQ&t=30s", kind: kindVideo, id: "g6Die8gVFn0"},
		{in: "https://youtu.be/g6Die8gVFn0?si=abc", kind: kindVideo, id: "g6Die8gVFn0"},
		{in: "youtube.com/shorts/ai1gIWacf0I", kind: kindVideo, id: "ai1gIWacf0I"},
		{in: "https://www.youtube.com/live/g6Die8gVFn0", kind: kindVideo, id: "g6Die8gVFn0"},
		{in: "https://www.youtube-nocookie.com/embed/g6Die8gVFn0", kind: kindVideo, id: "g6Die8gVFn0"},
		{in: "https://music.youtube.com/watch?v=g6Die8gVFn0", kind: kindVideo, id: "g6Die8gVFn0"},
		{in: "https://www.youtube.com/playlist?list=PLBsP89CPrMeNIuvr9j3_EQaMwaNJ6rhuQ", kind: kindPlaylist, id: "PLBsP89CPrMeNIuvr9j3_EQaMwaNJ6rhuQ"},
		{in: "https://www.youtube.com/results?search_query=postgress+internals", kind: kindSearch, query: "postgress internals"},
		{in: "youtube.com/results?search_query=postgres%20internals&sp=EgIQAQ%3D%3D", kind: kindSearch, query: "postgres internals", sp: "EgIQAQ=="},
		{in: "https://m.youtube.com/results?search_query=%D0%BF%D0%BE%D1%81%D1%82%D0%B3%D1%80%D0%B5%D1%81", kind: kindSearch, query: "постгрес"},
		{in: "https://www.youtube.com/results?search_query=++postgres++", kind: kindSearch, query: "postgres"},
	}
	for _, tt := range tests {
		got, err := parseAddress(tt.in)
		if err != nil {
			t.Errorf("%q: %v", tt.in, err)
			continue
		}
		want := address{target: target{kind: tt.kind, id: tt.id, query: tt.query, sp: tt.sp}, resolve: tt.resolve}
		if got != want {
			t.Errorf("%q: got %+v, want %+v", tt.in, got, want)
		}
	}

	for _, bad := range []string{
		"", "   ", "@", "https://vimeo.com/123", "https://www.youtube.com/", "https://www.youtube.com/watch",
		"https://www.youtube.com/watch?v=short", "https://youtu.be/", "ftp://youtube.com/@x",
		"https://www.youtube.com/channel/notachannel", "https://www.youtube.com/feed/subscriptions",
		"https://youtube.com.example.com/@x", "https://www.youtube.com/results",
		"https://www.youtube.com/results?search_query=", "https://www.youtube.com/results?search_query=%20%20",
		"https://www.youtube.com/results?sp=EgIQAQ%3D%3D",
	} {
		if got, err := parseAddress(bad); err == nil {
			t.Errorf("%q: got %+v, want an error", bad, got)
		}
	}
}

func TestExtractChannelTabs(t *testing.T) {
	page := fixture(t, "channel")
	if got := channelTitle(page); got != "Marques Brownlee" {
		t.Errorf("title = %q", got)
	}
	tabs := extractTabs(page)
	for _, name := range []string{"videos", "shorts", "shows", "playlists", "search"} {
		if tabs[name].params == "" {
			t.Errorf("no %q tab in %v", name, tabs)
		}
	}
}

func TestExtractVideos(t *testing.T) {
	l := extract(fixture(t, "videos"))
	if len(l.entries) != 30 || l.next == "" {
		t.Fatalf("%d entries, next %q", len(l.entries), l.next)
	}
	first := l.entries[0]
	if first.kind != entryVideo || first.id != "g6Die8gVFn0" || first.duration != 13*60*1000 || first.title == "" {
		t.Errorf("first = %+v", first)
	}
	for _, e := range l.entries {
		if e.kind != entryVideo || !videoIDPattern.MatchString(e.id) || e.duration == 0 {
			t.Errorf("entry %+v", e)
		}
	}

	more := extract(fixture(t, "videos_more"))
	if len(more.entries) != 30 || more.next == "" || more.next == l.next {
		t.Fatalf("continuation: %d entries, next %q", len(more.entries), more.next)
	}
}

func TestExtractShorts(t *testing.T) {
	l := extract(fixture(t, "shorts"))
	if len(l.entries) != 48 || l.next == "" {
		t.Fatalf("%d entries, next %q", len(l.entries), l.next)
	}
	if e := l.entries[0]; e.id != "ai1gIWacf0I" || e.title != "This can SEE Sound!" {
		t.Errorf("first = %+v", e)
	}
}

func TestExtractShowsAndPlaylists(t *testing.T) {
	shows := extract(fixture(t, "shows"))
	if len(shows.entries) != 8 || shows.next != "" {
		t.Fatalf("shows: %d entries, next %q", len(shows.entries), shows.next)
	}
	if e := shows.entries[0]; e.kind != entryPlaylist || e.id != "PLBsP89CPrMeNIuvr9j3_EQaMwaNJ6rhuQ" || e.title != "Retro Tech S2" || e.count == nil || *e.count != 5 {
		t.Errorf("first show = %+v", e)
	}

	lists := extract(fixture(t, "playlists"))
	if len(lists.entries) != 23 {
		t.Fatalf("playlists: %d entries", len(lists.entries))
	}
	for _, e := range lists.entries {
		if e.kind != entryPlaylist || e.count == nil {
			t.Errorf("playlist %+v", e)
		}
	}
	if e := lists.entries[2]; e.count == nil || *e.count != 6 {
		t.Errorf("third playlist = %+v, want 6 videos", e)
	}
}

func TestExtractPlaylist(t *testing.T) {
	page := fixture(t, "playlist")
	if got := playlistTitle(page); got != "Retro Tech S2" {
		t.Errorf("title = %q", got)
	}
	l := extract(page)
	if len(l.entries) != 5 || l.entries[0].id != "ifI_fwg55k8" || l.entries[0].duration == 0 {
		t.Fatalf("entries = %+v", l.entries)
	}
	// YouTube marks every playlist page with "load more", and the next page is empty.
	if l.next == "" {
		t.Error("no continuation token")
	}
	if more := extract(fixture(t, "playlist_more")); len(more.entries) != 0 || more.next != "" {
		t.Errorf("after the end: %+v", more)
	}
}

func TestExtractSearch(t *testing.T) {
	l := extract(fixture(t, "search"))
	if len(l.entries) < 20 || l.next == "" {
		t.Fatalf("%d entries, next %q", len(l.entries), l.next)
	}
	if e := l.entries[0]; e.kind != entryVideo || e.id != "Od6M0AXpcxQ" || e.duration != (17*60+14)*1000 {
		t.Errorf("first = %+v", e)
	}
}

func TestExtractSearchResults(t *testing.T) {
	first := extract(fixture(t, "search_results"))
	if len(first.entries) != 45 || first.next == "" {
		t.Fatalf("%d entries, next %q", len(first.entries), first.next)
	}
	videos := 0
	for _, e := range first.entries {
		if e.kind == entryVideo {
			videos++
			if !videoIDPattern.MatchString(e.id) || e.title == "" {
				t.Errorf("video %+v", e)
			}
		}
	}
	if videos != 40 {
		t.Errorf("videos = %d, want 40", videos)
	}

	more := extract(fixture(t, "search_results_more"))
	if len(more.entries) != 44 || more.next == "" || more.next == first.next {
		t.Fatalf("continuation: %d entries, next %q", len(more.entries), more.next)
	}
	videos = 0
	for _, e := range more.entries {
		if e.kind == entryVideo {
			videos++
		}
	}
	if videos != 41 {
		t.Errorf("continuation videos = %d, want 41", videos)
	}
}

func TestExtractDetails(t *testing.T) {
	d, ok := extractDetails(fixture(t, "watch"))
	if !ok {
		t.Fatal("no details")
	}
	if d.title != "OLED iPad Mini is The Most Apple Product They've Ever Appled" || d.author != "Marques Brownlee" ||
		d.publishedAt != "2026-11-03T00:00:00Z" || d.description == "" {
		t.Errorf("details = %+v", d)
	}
	if _, ok := extractDetails(fixture(t, "watch_missing")); ok {
		t.Error("a removed video has details")
	}
}

func TestSmallParsers(t *testing.T) {
	for in, want := range map[string]int64{"0:59": 59000, "4:05": 245000, "13:00": 780000, "1:02:03": 3723000} {
		if got, ok := parseClock(in); !ok || got != want {
			t.Errorf("parseClock(%q) = %d, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "LIVE", "SHORTS", "12", "1:2"} {
		if _, ok := parseClock(in); ok {
			t.Errorf("parseClock(%q) accepted", in)
		}
	}
	for in, want := range map[string]int{
		"1 video": 1, "6 videos": 6, "1,204 videos": 1204, "5 episodes": 5,
		// Pages in other languages, for sources whose titles are in them.
		"6 видео": 6, "1 204 видео": 1204, "1\u00a0204 видео": 1204, "1.204 Videos": 1204, "12 vidéos": 12,
	} {
		if got := leadingCount(in); got == nil || *got != want {
			t.Errorf("leadingCount(%q) = %v", in, got)
		}
	}
	for _, in := range []string{"Updated today", "1.2K videos", "13:00", "4K", "LIVE"} {
		if got := leadingCount(in); got != nil {
			t.Errorf("leadingCount(%q) = %v", in, *got)
		}
	}
	for in, want := range map[string]string{
		"Nov 3, 2026":                   "2026-11-03T00:00:00Z",
		"Premiered Mar 12, 2026":        "2026-03-12T00:00:00Z",
		"Streamed live on Jan 30, 2025": "2025-01-30T00:00:00Z",
		"3 days ago":                    "",
		"Scheduled for Feb 31, 2026":    "",
	} {
		if got := parseDate(in); got != want {
			t.Errorf("parseDate(%q) = %q, want %q", in, got, want)
		}
	}
}
