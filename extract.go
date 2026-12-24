package main

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Reading YouTube's pages. Their JSON is built for the website and changes shape often, so nothing
// here follows a fixed path from the top. Instead it walks the whole tree and picks out the pieces
// it knows by name — a video card, a playlist card, a "load more" marker — wherever they sit. Old
// and new card types are both known, so a page in either shape still reads.

// entry is one card found on a page.
type entry struct {
	kind     entryKind
	id       string // video id, or playlist id without the "VL" prefix
	title    string
	duration int64 // milliseconds; 0 = unknown
	count    *int  // playlists: number of videos, if shown
}

type entryKind int

const (
	entryVideo entryKind = iota + 1
	entryPlaylist
)

// listing is one page of cards, and the token for the next page ("" = last page).
type listing struct {
	entries []entry
	next    string
}

// extract reads the cards of a page, or of one continuation of it, in page order.
func extract(page map[string]any) listing {
	var l listing
	seen := map[string]bool{}
	add := func(e entry) {
		key := strconv.Itoa(int(e.kind)) + e.id
		if e.id == "" || seen[key] {
			return
		}
		seen[key] = true
		l.entries = append(l.entries, e)
	}
	// The cards are under "contents" on a first page, and under one of the "onResponseReceived…"
	// lists on a continuation. Headers, menus and side panels are left out on purpose.
	for _, root := range []string{"contents", "onResponseReceivedActions", "onResponseReceivedEndpoints", "onResponseReceivedCommands"} {
		walk(page[root], func(key string, v map[string]any) bool {
			switch key {
			case "lockupViewModel":
				if e, ok := fromLockup(v); ok {
					add(e)
				}
			case "shortsLockupViewModel":
				add(fromShortsLockup(v))
			case "gridShowRenderer":
				add(fromGridShow(v))
			case "videoRenderer", "gridVideoRenderer", "playlistVideoRenderer", "compactVideoRenderer":
				add(fromVideoRenderer(v))
			case "reelItemRenderer":
				add(entry{kind: entryVideo, id: str(v, "videoId"), title: text(v["headline"])})
			case "gridPlaylistRenderer", "playlistRenderer":
				add(entry{kind: entryPlaylist, id: str(v, "playlistId"), title: text(v["title"]),
					count: leadingCount(text(v["videoCountText"]))})
			case "continuationItemRenderer", "continuationItemViewModel":
				if t := continuationToken(v); t != "" {
					l.next = t // the last one on the page is the page's own "load more"
				}
			default:
				return true
			}
			return false
		})
	}
	return l
}

func fromLockup(v map[string]any) (entry, bool) {
	id := str(v, "contentId")
	title := str(v, "metadata", "lockupMetadataViewModel", "title", "content")
	badges := badgeTexts(v)
	switch ct := str(v, "contentType"); {
	case ct == "LOCKUP_CONTENT_TYPE_VIDEO":
		e := entry{kind: entryVideo, id: id, title: title}
		for _, b := range badges {
			if d, ok := parseClock(b); ok {
				e.duration = d
				break
			}
		}
		return e, true
	case strings.HasPrefix(ct, "LOCKUP_CONTENT_TYPE_") && playlistIDPattern.MatchString(id):
		// PLAYLIST, SHOW, PODCAST, ALBUM… — all lists of videos.
		e := entry{kind: entryPlaylist, id: id, title: title}
		for _, b := range badges {
			if n := leadingCount(b); n != nil {
				e.count = n
				break
			}
		}
		return e, true
	}
	return entry{}, false
}

func fromShortsLockup(v map[string]any) entry {
	id := str(v, "onTap", "innertubeCommand", "reelWatchEndpoint", "videoId")
	if id == "" {
		id = strings.TrimPrefix(str(v, "entityId"), "shorts-shelf-item-")
	}
	if !videoIDPattern.MatchString(id) {
		return entry{}
	}
	return entry{kind: entryVideo, id: id, title: str(v, "overlayMetadata", "primaryText", "content")}
}

func fromGridShow(v map[string]any) entry {
	id := strings.TrimPrefix(str(v, "navigationEndpoint", "browseEndpoint", "browseId"), "VL")
	e := entry{kind: entryPlaylist, id: id, title: text(v["title"])}
	walk(v, func(key string, o map[string]any) bool {
		if key == "thumbnailOverlayBottomPanelRenderer" {
			e.count = leadingCount(text(o["text"]))
			return false
		}
		return true
	})
	return e
}

func fromVideoRenderer(v map[string]any) entry {
	e := entry{kind: entryVideo, id: str(v, "videoId"), title: text(v["title"])}
	if d, ok := parseClock(text(v["lengthText"])); ok {
		e.duration = d
	} else if s, err := strconv.ParseInt(str(v, "lengthSeconds"), 10, 64); err == nil {
		e.duration = s * 1000
	}
	return e
}

// badgeTexts collects the small labels drawn on a card's thumbnail: "13:00", "6 videos", "LIVE".
func badgeTexts(v map[string]any) []string {
	var out []string
	walk(v, func(key string, o map[string]any) bool {
		if key == "thumbnailBadgeViewModel" {
			if t := str(o, "text"); t != "" {
				out = append(out, t)
			}
			return false
		}
		return true
	})
	return out
}

func continuationToken(v map[string]any) string {
	token := ""
	walk(v, func(key string, o map[string]any) bool {
		if key == "continuationCommand" {
			if t := str(o, "token"); t != "" {
				token = t
				return false
			}
		}
		return true
	})
	return token
}

// tab is one tab of a channel page.
type tab struct {
	title  string
	params string // what to send with browse to open it
}

// extractTabs reads a channel page's tabs, keyed by the last part of their address: "videos",
// "shorts", "shows", "playlists", "search"…
func extractTabs(page map[string]any) map[string]tab {
	tabs := map[string]tab{}
	walk(page["contents"], func(key string, v map[string]any) bool {
		if key != "tabRenderer" && key != "expandableTabRenderer" {
			return true
		}
		addr := str(v, "endpoint", "commandMetadata", "webCommandMetadata", "url")
		name := addr[strings.LastIndex(addr, "/")+1:]
		params := str(v, "endpoint", "browseEndpoint", "params")
		if name != "" && params != "" {
			tabs[name] = tab{title: str(v, "title"), params: params}
		}
		return false // a tab's content is not more tabs
	})
	return tabs
}

// channelTitle is the channel's name, from its page.
func channelTitle(page map[string]any) string {
	return str(page, "metadata", "channelMetadataRenderer", "title")
}

// playlistTitle is a playlist's name, from its page. Empty means the page is not a playlist.
func playlistTitle(page map[string]any) string {
	if t := str(page, "metadata", "playlistMetadataRenderer", "title"); t != "" {
		return t
	}
	if t := str(page, "header", "pageHeaderRenderer", "pageTitle"); t != "" {
		return t
	}
	return text(get(page, "header", "playlistHeaderRenderer", "title"))
}

// details is what a watch page says about its video.
type details struct {
	title       string
	author      string
	publishedAt string // RFC 3339, or "" if the date could not be read
	description string
}

// extractDetails reads a watch page. ok is false when the page has no video on it: YouTube
// answers an unknown or removed video with a "not available" page, not an error.
func extractDetails(page map[string]any) (details, bool) {
	var d details
	found := false
	walk(page["contents"], func(key string, v map[string]any) bool {
		switch key {
		case "videoPrimaryInfoRenderer":
			found = true
			d.title = text(v["title"])
			d.publishedAt = parseDate(text(v["dateText"]))
		case "videoSecondaryInfoRenderer":
			d.author = text(get(v, "owner", "videoOwnerRenderer", "title"))
			d.description = str(v, "attributedDescription", "content")
			if d.description == "" {
				d.description = text(v["description"])
			}
		default:
			return true
		}
		return false
	})
	return d, found && d.title != ""
}

var (
	clockPattern = regexp.MustCompile(`^\d{1,3}(:\d{2}){1,2}$`)
	// A number, then a word: "1,204 videos", "5 episodes", "1 204 видео", "1.204 Videos". The
	// word is not checked, so it works in every language the pages may come in. It is only read
	// where YouTube puts a count; "1.2K videos" is not an exact count, and is not read.
	countPattern = regexp.MustCompile(`^(\d[\d,.\s\x{00a0}\x{202f}]*?)\s+\pL`)
	datePattern  = regexp.MustCompile(`[A-Z][a-z]{2} \d{1,2}, \d{4}`)
)

// parseClock reads "4:05" or "1:02:03" as milliseconds.
func parseClock(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if !clockPattern.MatchString(s) {
		return 0, false
	}
	var total int64
	for part := range strings.SplitSeq(s, ":") {
		n, _ := strconv.ParseInt(part, 10, 64)
		total = total*60 + n
	}
	return total * 1000, true
}

// leadingCount reads "1,204 videos" or "5 episodes" as a number. nil if it is not a count.
func leadingCount(s string) *int {
	m := countPattern.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return nil
	}
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, m[1])
	n, err := strconv.Atoi(digits)
	if err != nil {
		return nil
	}
	return &n
}

// parseDate finds a date such as "Nov 3, 2026" in "Premiered Nov 3, 2026" or "Streamed live on
// Nov 3, 2026". Only English month names are read: in a source whose titles are in another language
// the pages come in that language, the date is not found here, and getItem takes it from yt-dlp
// instead. YouTube shows a day, not a time, so the result is midnight UTC of that day.
func parseDate(s string) string {
	m := datePattern.FindString(s)
	if m == "" {
		return ""
	}
	t, err := time.Parse("Jan 2, 2006", m)
	if err != nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// walk calls visit for every object in the tree under a key. visit returns whether to look inside
// that object too.
//
// Lists are walked in order, so cards come out in page order. An object's keys are walked sorted:
// decoded JSON objects have no order of their own in Go, and the result must not change from one
// run to the next.
func walk(n any, visit func(key string, v map[string]any) bool) {
	switch n := n.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(n)) {
			walkKey(key, n[key], visit)
		}
	case []any:
		for _, v := range n {
			walk(v, visit)
		}
	}
}

func walkKey(key string, v any, visit func(string, map[string]any) bool) {
	if o, ok := v.(map[string]any); ok && !visit(key, o) {
		return
	}
	walk(v, visit)
}

// get follows a path of object keys (string) and list indexes (int). nil if any step is missing.
func get(n any, path ...any) any {
	for _, step := range path {
		switch s := step.(type) {
		case string:
			o, ok := n.(map[string]any)
			if !ok {
				return nil
			}
			n = o[s]
		case int:
			a, ok := n.([]any)
			if !ok || s < 0 || s >= len(a) {
				return nil
			}
			n = a[s]
		}
	}
	return n
}

// str is get for a string value. "" if missing or not a string.
func str(n any, path ...any) string {
	s, _ := get(n, path...).(string)
	return s
}

// text reads YouTube's three ways of writing text: {"simpleText": …}, {"runs": [{"text": …}]},
// and {"content": …}.
func text(n any) string {
	o, ok := n.(map[string]any)
	if !ok {
		return ""
	}
	if s, ok := o["simpleText"].(string); ok {
		return s
	}
	if s, ok := o["content"].(string); ok {
		return s
	}
	runs, _ := o["runs"].([]any)
	var b strings.Builder
	for _, r := range runs {
		b.WriteString(str(r, "text"))
	}
	return b.String()
}
