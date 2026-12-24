package main

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Item ids, as the host sees them. All are built from YouTube's own ids, so they stay the same
// across restarts.
//
//	ch:<channel id>:<tab>   a channel's tab — videos, shorts, shows or playlists — at the top of a
//	                        channel source
//	pl:<playlist id>        a playlist, under the playlists tab
//	show:<playlist id>      a show, under the shows tab (on YouTube, a show is a playlist)
//	v:<video id>            a video, wherever it is listed
//
// The protocol wants an id to name one thing for good, in every source: that is why a tab's id
// holds its channel. The host remembers imported files by id, so the format of "v:" must never
// change: every "in library" mark would be lost.
//
// A playlist source lists its videos at the top. A video source lists its one video there. A
// search source lists the videos and Shorts its search returns at the top.

// channelTabs are the tabs a channel source shows, in order, with their labels. A tab the channel
// does not have is left out.
var channelTabs = []struct{ id, label string }{
	{"videos", "Videos"},
	{"shorts", "Shorts"},
	{"shows", "Shows"},
	{"playlists", "Playlists"},
}

const (
	defaultPageSize = 200
	maxPageSize     = 1000

	// What a channel's search tab is opened with, if its page did not say.
	searchTabParams = "EgZzZWFyY2jyBgQKAloA"
)

// source serves one source: one channel, playlist, video or search.
type source struct {
	host *conn
	yt   *innertube
	dl   *ytdlp // nil without yt-dlp: the source can browse, but not download

	mu           sync.Mutex
	configured   bool
	addr         address
	found        *found               // nil until the address has been looked up on YouTube
	videos       map[string]videoInfo // what listings said about each video, by video id
	folders      map[string]folderInfo
	lastProgress map[string]progressMark // by download request id

	lookupMu sync.Mutex // one lookup on YouTube at a time
}

// found is what the source's address turned out to be on YouTube.
type found struct {
	target
	tabs map[string]tab // a channel's tabs
}

// videoInfo is what a listing said about a video. getItem uses it to say where the video lives,
// and how long it is: the watch page says neither.
type videoInfo struct {
	parent   *string
	duration int64
	title    string // as listed, in the source's title language; download names the file after it
}

type folderInfo struct {
	label string
	count *int
}

func newSource(yt *innertube, dl *ytdlp) *source {
	return &source{yt: yt, dl: dl, videos: map[string]videoInfo{}, folders: map[string]folderInfo{}, lastProgress: map[string]progressMark{}}
}

// listedCaps says how the host can import a video, in a listing. Listings must be fast, so it is a
// guess: with yt-dlp, a video has speech, and almost every video has YouTube's automatic captions.
// getItem gives the exact answer. Without yt-dlp nothing can be imported, and the host shows
// videos greyed out.
func (s *source) listedCaps() []string {
	if s.dl == nil {
		return nil
	}
	return []string{capSTT, capCC}
}

// handle is the entry point for every message from the host.
func (s *source) handle(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case "getSourceTypeInfo":
		return info(), nil
	case "setOptions":
		return s.setOptions(ctx, params)
	case "ping":
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.configured {
			return status{Status: statusNotConfigured}, nil
		}
		return status{Status: statusReady}, nil
	case "shutdown":
		return nil, nil // nothing to save; the host closes stdin next, and serve returns
	}

	s.mu.Lock()
	configured := s.configured
	s.mu.Unlock()
	if !configured {
		switch method {
		case "getItems", "getItem", "search", "getCaptions", "download":
			return nil, newError(codeNotConfigured, "This source has not been set up yet.")
		}
	}

	switch method {
	case "getItems":
		var in struct {
			ParentID *string `json:"parent_id"`
			Limit    int     `json:"limit"`
			Cursor   *string `json:"cursor"`
		}
		if err := decode(params, &in); err != nil {
			return nil, err
		}
		return s.getItems(ctx, in.ParentID, in.Cursor, in.Limit)
	case "getItem":
		id, err := decodeID(params)
		if err != nil {
			return nil, err
		}
		return s.getItem(ctx, id)
	case "search":
		var in struct {
			Query  string  `json:"query"`
			Limit  int     `json:"limit"`
			Cursor *string `json:"cursor"`
		}
		if err := decode(params, &in); err != nil {
			return nil, err
		}
		return s.search(ctx, in.Query, in.Cursor, in.Limit)
	case "getCaptions":
		id, err := decodeID(params)
		if err != nil {
			return nil, err
		}
		return s.getCaptions(ctx, id)
	case "download":
		var in struct {
			ID    string    `json:"id"`
			Track *string   `json:"track"`
			Sink  *sinkSpec `json:"sink"`
		}
		if err := decode(params, &in); err != nil {
			return nil, err
		}
		return s.download(ctx, in.ID, in.Track, in.Sink)
	}
	return nil, newError(codeMethodNotFound, "Unknown method.")
}

func info() sourceTypeInfo {
	var info sourceTypeInfo
	info.Versions.Protocol = protocolVersion
	info.Versions.SourceType = version
	info.About = about{
		ID:          "freedom.youtube",
		Name:        "YouTube",
		Author:      "Freedom",
		Description: "Browse a YouTube channel — its videos, Shorts, shows and playlists — or a single playlist, video or search.",
	}
	info.Features = []string{"search"}
	info.Options = []optionSpec{
		{
			Name:        "url",
			Label:       "Channel, video, playlist or search address",
			Description: "A channel (youtube.com/@name), a video (youtube.com/watch?v=…, youtu.be/…, a Shorts link), a playlist (youtube.com/playlist?list=…) or search results (youtube.com/results?search_query=…).",
			Type:        "string",
			Required:    true,
		},
		{
			Name:  "language",
			Label: "Titles in",
			Description: "YouTube shows a title in this language when the channel, or YouTube itself, has translated it, " +
				"and as the channel wrote it otherwise. To see a channel's own titles, pick its language. " +
				"Downloaded files are named the same way.",
			Type:    "select",
			Value:   defaultLanguage,
			Choices: languageChoices(),
		},
	}
	return info
}

func (s *source) setOptions(ctx context.Context, params json.RawMessage) (any, error) {
	var in struct {
		URL      *string `json:"url"`
		Language *string `json:"language"`
	}
	if err := decode(params, &in); err != nil {
		return nil, err
	}
	lang := defaultLanguage // a source saved before the option existed
	if in.Language != nil && *in.Language != "" {
		if !isLanguage(*in.Language) {
			return nil, fieldError("language", "Pick a language from the list.")
		}
		lang = *in.Language
	}
	// Before the lookup, so even the first page comes back in the chosen language.
	s.yt.setLanguage(lang)
	if in.URL == nil || strings.TrimSpace(*in.URL) == "" {
		return nil, fieldError("url", "Paste the address of a YouTube channel, playlist, video or search.")
	}
	addr, err := parseAddress(*in.URL)
	if err != nil {
		return nil, fieldError("url", "This is not the address of a YouTube channel, playlist, video or search.")
	}
	s.mu.Lock()
	s.addr = addr
	s.mu.Unlock()

	_, err = s.lookup(ctx)
	switch errorCode(err) {
	case 0:
	case codeNotFound:
		return nil, fieldError("url", "YouTube has no channel, playlist or video at this address, or it is private.")
	case codeCancelled:
		return nil, err
	default:
		// The address looks right, but YouTube could not say so now. Save the source anyway; it is
		// looked up again on first use.
		s.mu.Lock()
		s.configured = true
		s.mu.Unlock()
		return status{Status: statusUnavailable, Message: "YouTube is not answering. Orbuzo will try again when you open this source."}, nil
	}
	s.mu.Lock()
	s.configured = true
	s.mu.Unlock()
	return status{Status: statusReady}, nil
}

// lookup finds out what the source's address is on YouTube, once. Until it succeeds, every call
// tries again.
func (s *source) lookup(ctx context.Context) (*found, error) {
	s.lookupMu.Lock()
	defer s.lookupMu.Unlock()
	s.mu.Lock()
	f, addr := s.found, s.addr
	s.mu.Unlock()
	if f != nil {
		return f, nil
	}

	t := addr.target
	if addr.resolve != "" {
		page, err := s.yt.resolveURL(ctx, addr.resolve)
		if err != nil {
			return nil, err
		}
		id := str(page, "endpoint", "browseEndpoint", "browseId")
		if !channelIDPattern.MatchString(id) {
			return nil, newError(codeNotFound, "YouTube has no channel at this address.")
		}
		t = target{kind: kindChannel, id: id}
	}

	f = &found{target: t}
	switch t.kind {
	case kindSearch:
		// Nothing to resolve: the search is read when the source is listed.
	case kindChannel:
		page, err := s.yt.browse(ctx, t.id, "", "")
		if err != nil {
			return nil, err
		}
		f.tabs = extractTabs(page)
		if channelTitle(page) == "" && len(f.tabs) == 0 {
			return nil, newError(codeNotFound, "YouTube has no channel at this address.")
		}
	case kindPlaylist:
		page, err := s.yt.browse(ctx, "VL"+t.id, "", "")
		if err != nil {
			return nil, err
		}
		if playlistTitle(page) == "" {
			return nil, newError(codeNotFound, "YouTube has no playlist at this address, or it is private.")
		}
	case kindVideo:
		if _, err := s.details(ctx, t.id); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	s.found = f
	s.mu.Unlock()
	return f, nil
}

func (s *source) getItems(ctx context.Context, parentID, cursor *string, limit int) (any, error) {
	f, err := s.lookup(ctx)
	if err != nil {
		return nil, err
	}

	if parentID == nil {
		switch f.kind {
		case kindChannel:
			var items []item
			for _, t := range channelTabs {
				if _, ok := f.tabs[t.id]; ok {
					items = append(items, item{ID: tabID(f.id, t.id), Label: t.label, Type: typeFolder})
				}
			}
			return onePage(items), nil
		case kindPlaylist:
			return s.list(ctx, cursor, limit, s.openPlaylist(f.id), s.videoUnder(nil))
		case kindSearch:
			return s.listWith(ctx, cursor, limit, s.openSearch(f), s.yt.searchMore, s.videoUnder(nil))
		default: // kindVideo
			d, err := s.details(ctx, f.id)
			if err != nil {
				return nil, err
			}
			return onePage([]item{s.videoItem(f.id, d.title, 0, nil)}), nil
		}
	}

	id := *parentID
	if f.kind == kindChannel {
		if tabName, ok := tabOf(f.id, id); ok {
			t, ok := f.tabs[tabName]
			if !ok {
				return nil, newError(codeNotFound, "This folder no longer exists.")
			}
			open := func(ctx context.Context) (map[string]any, error) { return s.yt.browse(ctx, f.id, t.params, "") }
			if tabName == "videos" || tabName == "shorts" {
				return s.list(ctx, cursor, limit, open, s.videoUnder(parentID))
			}
			return s.list(ctx, cursor, limit, open, s.playlistUnder(f.id, tabName))
		}
		if listID, ok := playlistOf(id); ok {
			return s.list(ctx, cursor, limit, s.openPlaylist(listID), s.videoUnder(parentID))
		}
	}
	return nil, newError(codeNotFound, "This folder no longer exists.")
}

func (s *source) getItem(ctx context.Context, id string) (any, error) {
	f, err := s.lookup(ctx)
	if err != nil {
		return nil, err
	}

	if videoID, ok := strings.CutPrefix(id, "v:"); ok && videoIDPattern.MatchString(videoID) {
		d, err := s.details(ctx, videoID)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		known, seen := s.videos[videoID]
		if seen && d.title != "" {
			known.title = d.title
			s.videos[videoID] = known
		}
		s.mu.Unlock()
		parent := known.parent
		if !seen && f.kind == kindChannel {
			parent = ptr(tabID(f.id, "videos"))
		}
		it := s.videoItem(videoID, d.title, 0, parent)
		it.Meta = &meta{Title: d.title, Author: d.author, PublishedAt: d.publishedAt, Description: d.description}
		if err := s.exactCaps(ctx, videoID, &it); err != nil {
			return nil, err
		}
		return it, nil
	}

	if f.kind == kindChannel {
		for _, t := range channelTabs {
			if tabID(f.id, t.id) == id {
				if _, ok := f.tabs[t.id]; ok {
					return item{ID: id, Label: t.label, Type: typeFolder}, nil
				}
			}
		}
		if listID, ok := playlistOf(id); ok {
			parent := tabID(f.id, "playlists")
			if strings.HasPrefix(id, "show:") {
				parent = tabID(f.id, "shows")
			}
			s.mu.Lock()
			fi, seen := s.folders[id]
			s.mu.Unlock()
			if !seen {
				page, err := s.yt.browse(ctx, "VL"+listID, "", "")
				if err != nil {
					return nil, err
				}
				if fi.label = playlistTitle(page); fi.label == "" {
					return nil, newError(codeNotFound, "This playlist is not on YouTube any more, or it is private.")
				}
			}
			return item{ID: id, ParentID: &parent, Label: fi.label, Type: typeFolder, ItemsCount: fi.count}, nil
		}
	}
	return nil, newError(codeNotFound, "This item is not on YouTube any more.")
}

// search finds videos. In a channel source it is the channel's own search. In a playlist or video
// source, it matches titles of what the source lists. The query is the user's words: it is never
// logged.
func (s *source) search(ctx context.Context, query string, cursor *string, limit int) (any, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return onePage(nil), nil
	}
	f, err := s.lookup(ctx)
	if err != nil {
		return nil, err
	}

	switch f.kind {
	case kindChannel:
		params := f.tabs["search"].params
		if params == "" {
			params = searchTabParams
		}
		open := func(ctx context.Context) (map[string]any, error) { return s.yt.browse(ctx, f.id, params, query) }
		return s.list(ctx, cursor, limit, open, func(e entry) (item, bool) {
			if e.kind != entryVideo {
				return item{}, false
			}
			// Say where the video lives, if a listing showed it. Otherwise it is one of the
			// channel's videos.
			s.mu.Lock()
			known, seen := s.videos[e.id]
			s.mu.Unlock()
			if seen {
				return s.videoItem(e.id, e.title, e.duration, known.parent), true
			}
			return s.videoItem(e.id, e.title, e.duration, ptr(tabID(f.id, "videos"))), true
		})
	case kindPlaylist:
		words := strings.ToLower(query)
		under := s.videoUnder(nil)
		return s.list(ctx, cursor, limit, s.openPlaylist(f.id), func(e entry) (item, bool) {
			if !strings.Contains(strings.ToLower(e.title), words) {
				return item{}, false
			}
			return under(e)
		})
	case kindSearch:
		words := strings.ToLower(query)
		under := s.videoUnder(nil)
		return s.listWith(ctx, cursor, limit, s.openSearch(f), s.yt.searchMore, func(e entry) (item, bool) {
			if !strings.Contains(strings.ToLower(e.title), words) {
				return item{}, false
			}
			return under(e)
		})
	default: // kindVideo
		d, err := s.details(ctx, f.id)
		if err != nil {
			return nil, err
		}
		if !strings.Contains(strings.ToLower(d.title), strings.ToLower(query)) {
			return onePage(nil), nil
		}
		return onePage([]item{s.videoItem(f.id, d.title, 0, nil)}), nil
	}
}

// details fetches a video's watch page.
func (s *source) details(ctx context.Context, videoID string) (details, error) {
	page, err := s.yt.watchPage(ctx, videoID)
	if err != nil {
		return details{}, err
	}
	d, ok := extractDetails(page)
	if !ok {
		return details{}, newError(codeNotFound, "This video is not on YouTube any more, or it is private.")
	}
	return d, nil
}

// pageOpener fetches the first part of a page. Later parts come from its continuation tokens.
type pageOpener func(ctx context.Context) (map[string]any, error)

// pageMore fetches the next part of a page from a continuation token.
type pageMore func(ctx context.Context, token string) (map[string]any, error)

func (s *source) openPlaylist(listID string) pageOpener {
	return func(ctx context.Context) (map[string]any, error) { return s.yt.browse(ctx, "VL"+listID, "", "") }
}

func (s *source) openSearch(f *found) pageOpener {
	return func(ctx context.Context) (map[string]any, error) { return s.yt.searchPage(ctx, f.query, f.sp) }
}

// To fill the host's page, a listing reads at most maxFetches YouTube pages, and starts no new
// one after fillBudget. YouTube sends 30 to 100 cards a page, and answers in about a second; the
// budget keeps a slow day inside the protocol's 30 seconds.
const (
	maxFetches = 3
	fillBudget = 10 * time.Second
)

// list returns one page of items, converting each card it finds with convert.
//
// YouTube hands out a page at a time, with a token for the next. The cursor is "offset.token": the
// token of the YouTube page to read next ("" for the first), and how many of its items the host
// already has — so a host asking for fewer items than YouTube sends still gets every one.
//
// To fill the host's page, list reads up to maxFetches YouTube pages. That also finds the end of a
// short playlist: YouTube puts a "load more" marker on every playlist page, and the page after it
// is empty.
func (s *source) list(ctx context.Context, cursor *string, limit int, open pageOpener, convert func(entry) (item, bool)) (any, error) {
	return s.listWith(ctx, cursor, limit, open, s.yt.more, convert)
}

// listWith is list with the endpoint for continuation pages chosen by the caller: browse for
// channels and playlists, search for search results.
func (s *source) listWith(ctx context.Context, cursor *string, limit int, open pageOpener, more pageMore, convert func(entry) (item, bool)) (any, error) {
	if limit <= 0 {
		limit = defaultPageSize
	}
	limit = min(limit, maxPageSize)
	offset, token, err := parseCursor(cursor)
	if err != nil {
		return nil, err
	}

	started := time.Now()
	out := itemPage{Items: []item{}}
	for fetch := 0; ; fetch++ {
		var page map[string]any
		if token == "" {
			page, err = open(ctx)
		} else {
			page, err = more(ctx, token)
		}
		if err != nil {
			if fetch == 0 || errorCode(err) == codeCancelled {
				return nil, err
			}
			// Keep what we have. The host asks for this page again when it wants more.
			out.NextCursor = ptr("0." + token)
			return out, nil
		}
		l := extract(page)

		var items []item
		for _, e := range l.entries {
			if it, ok := convert(e); ok {
				items = append(items, it)
			}
		}
		offset = min(offset, len(items))
		room := limit - len(out.Items)
		if len(items)-offset > room {
			out.Items = append(out.Items, items[offset:offset+room]...)
			out.NextCursor = ptr(strconv.Itoa(offset+room) + "." + token)
			return out, nil
		}
		out.Items = append(out.Items, items[offset:]...)
		offset = 0

		if l.next == "" {
			return out, nil
		}
		token = l.next
		if len(out.Items) == limit || fetch+1 == maxFetches || time.Since(started) > fillBudget {
			out.NextCursor = ptr("0." + token)
			return out, nil
		}
	}
}

// videoUnder converts video cards into file items under parent, and remembers them.
func (s *source) videoUnder(parent *string) func(entry) (item, bool) {
	return func(e entry) (item, bool) {
		if e.kind != entryVideo {
			return item{}, false
		}
		s.mu.Lock()
		known := s.videos[e.id]
		known.parent = parent
		if e.duration > 0 {
			known.duration = e.duration
		}
		if e.title != "" {
			known.title = e.title
		}
		s.videos[e.id] = known
		s.mu.Unlock()
		return s.videoItem(e.id, e.title, e.duration, parent), true
	}
}

// playlistUnder converts playlist cards into folders under a channel tab, and remembers them.
func (s *source) playlistUnder(channelID, tabName string) func(entry) (item, bool) {
	parent := tabID(channelID, tabName)
	prefix := "pl:"
	if tabName == "shows" {
		prefix = "show:"
	}
	return func(e entry) (item, bool) {
		if e.kind != entryPlaylist {
			return item{}, false
		}
		id := prefix + e.id
		label := e.title
		if label == "" {
			label = "Untitled playlist"
		}
		s.mu.Lock()
		s.folders[id] = folderInfo{label: label, count: e.count}
		s.mu.Unlock()
		return item{ID: id, ParentID: &parent, Label: label, Type: typeFolder, ItemsCount: e.count}, true
	}
}

// videoItem is a video's row. duration is in milliseconds; 0 means "use what a listing said, if
// anything".
func (s *source) videoItem(videoID, title string, duration int64, parent *string) item {
	if title == "" {
		title = "Untitled video"
	}
	if duration <= 0 {
		s.mu.Lock()
		duration = s.videos[videoID].duration
		s.mu.Unlock()
	}
	it := item{ID: "v:" + videoID, ParentID: parent, Label: title, Type: typeFile, Caps: s.listedCaps()}
	if duration > 0 {
		it.DurationMS = &duration
	}
	return it
}

// tabID is the item id of a channel's tab.
func tabID(channelID, tabName string) string { return "ch:" + channelID + ":" + tabName }

// tabOf returns the name of the tab an item id stands for, if it is one of this channel's.
func tabOf(channelID, id string) (string, bool) {
	for _, t := range channelTabs {
		if tabID(channelID, t.id) == id {
			return t.id, true
		}
	}
	return "", false
}

// playlistOf returns the YouTube playlist id inside a "pl:" or "show:" item id.
func playlistOf(id string) (string, bool) {
	for _, prefix := range []string{"pl:", "show:"} {
		if listID, ok := strings.CutPrefix(id, prefix); ok && playlistIDPattern.MatchString(listID) {
			return listID, true
		}
	}
	return "", false
}

func parseCursor(cursor *string) (int, string, error) {
	if cursor == nil || *cursor == "" {
		return 0, "", nil
	}
	off, token, ok := strings.Cut(*cursor, ".")
	n, err := strconv.Atoi(off)
	if !ok || err != nil || n < 0 {
		return 0, "", newError(codeInvalidParams, "This listing changed. Open the folder again.")
	}
	return n, token, nil
}

func onePage(items []item) itemPage {
	if items == nil {
		items = []item{}
	}
	return itemPage{Items: items}
}

// isLoopback accepts only an address on this computer: the protocol's sinks are never anywhere
// else.
func isLoopback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	return host == "127.0.0.1" || host == "::1"
}

func decode(params json.RawMessage, v any) error {
	if len(params) == 0 {
		return nil
	}
	if err := json.Unmarshal(params, v); err != nil {
		return newError(codeInvalidParams, "The request was not understood.")
	}
	return nil
}

func decodeID(params json.RawMessage) (string, error) {
	var in struct {
		ID string `json:"id"`
	}
	if err := decode(params, &in); err != nil {
		return "", err
	}
	if in.ID == "" {
		return "", newError(codeInvalidParams, "The request did not say which item.")
	}
	return in.ID, nil
}

// fieldError is a setOptions refusal that says which setting is wrong.
func fieldError(name, message string) *rpcError {
	return &rpcError{
		Code:    codeInvalidParams,
		Message: "Some settings need fixing.",
		Data:    map[string]any{"fields": map[string]string{name: message}},
	}
}

func ptr[T any](v T) *T { return &v }
