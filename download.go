package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Getting a video's audio or captions to the host. yt-dlp (ytdlp.go) does the YouTube part; this
// file decides what to fetch, and sends it to the one-time address the host opened (the sink).

const (
	// keepAliveEvery is how often a download says it is still working, while yt-dlp reads
	// YouTube's player and before bytes flow. The host gives up after 60 silent seconds.
	keepAliveEvery = 15 * time.Second

	// A caption file is text: a few hundred KB for hours of speech.
	maxCaptionFile = 16 << 20
)

var errNoYtdlp = newError(codeAccessDenied, "To download from YouTube, this plugin needs yt-dlp in its folder. See its README.")

// exactCaps replaces a video's guessed caps with what yt-dlp says, and adds what it knows that the
// watch page does not: the length, the spoken language.
func (s *source) exactCaps(ctx context.Context, videoID string, it *item) error {
	if s.dl == nil {
		return nil
	}
	info, err := s.dl.info(ctx, videoID)
	switch errorCode(err) {
	case 0:
	case codeCancelled, codeNotFound:
		return err
	case codeAccessDenied:
		it.Caps = nil // private, members only, age-restricted…: it cannot be imported
		return nil
	default:
		return nil // YouTube or yt-dlp is having a bad moment; keep the guess
	}

	var caps []string
	if _, ok := pickAudio(info); ok && !isLive(info) {
		caps = append(caps, capSTT)
	}
	if len(captionTracks(info)) > 0 {
		caps = append(caps, capCC)
	}
	it.Caps = caps
	if info.Duration > 0 {
		d := int64(info.Duration * 1000)
		it.DurationMS = &d
		s.mu.Lock()
		known := s.videos[videoID]
		known.duration = d
		s.videos[videoID] = known
		s.mu.Unlock()
	}
	if it.Meta != nil {
		it.Meta.Language = spokenLanguage(info)
		if it.Meta.PublishedAt == "" {
			if t, err := time.Parse("20060102", info.UploadDate); err == nil {
				it.Meta.PublishedAt = t.UTC().Format(time.RFC3339)
			}
		}
	}
	return nil
}

// fileTitle is what a downloaded file is named after: the title the user saw in the listing. yt-dlp
// gives the video's original title, whatever language it is asked for, while the listings show
// YouTube's translation into the source's title language — so a file named by yt-dlp could be in a
// different language from the row the user clicked. The title is the listing's, then the watch
// page's (asked for in the same language), then yt-dlp's.
func (s *source) fileTitle(ctx context.Context, videoID string, info *ytInfo) string {
	s.mu.Lock()
	title := s.videos[videoID].title
	s.mu.Unlock()
	if strings.TrimSpace(title) == "" {
		if d, err := s.details(ctx, videoID); err == nil {
			title = d.title
		}
	}
	if strings.TrimSpace(title) == "" {
		title = info.Title
	}
	if title = strings.TrimSpace(title); title == "" {
		title = "YouTube " + videoID
	}
	return title
}

func isLive(info *ytInfo) bool {
	return info.LiveStatus == "is_live" || info.LiveStatus == "is_upcoming" || info.LiveStatus == "post_live"
}

// getCaptions lists a video's caption tracks, from yt-dlp's description of it. Nothing is
// downloaded.
func (s *source) getCaptions(ctx context.Context, id string) (any, error) {
	videoID, ok := strings.CutPrefix(id, "v:")
	if !ok || !videoIDPattern.MatchString(videoID) {
		return nil, newError(codeNotFound, "This item is not on YouTube any more.")
	}
	tracks := []captionTrack{}
	if s.dl == nil {
		return map[string]any{"tracks": tracks}, nil
	}
	info, err := s.dl.info(ctx, videoID)
	if err != nil {
		return nil, err
	}
	for _, t := range captionTracks(info) {
		tracks = append(tracks, t.captionTrack)
	}
	return map[string]any{"tracks": tracks}, nil
}

// download sends a video's audio, or one of its caption tracks, to the host's sink. The source
// plugin never learns where the host saves it.
func (s *source) download(ctx context.Context, id string, track *string, sink *sinkSpec) (any, error) {
	if sink == nil || sink.Kind != "http" || !isLoopback(sink.URL) {
		return nil, newError(codeInvalidParams, "This plugin can only send files to the app over http on this computer.")
	}
	videoID, ok := strings.CutPrefix(id, "v:")
	if !ok || !videoIDPattern.MatchString(videoID) {
		if strings.HasPrefix(id, "ch:") || strings.HasPrefix(id, "pl:") || strings.HasPrefix(id, "show:") {
			return nil, newError(codeInvalidParams, "A folder cannot be downloaded.")
		}
		return nil, newError(codeNotFound, "This item is not on YouTube any more.")
	}
	if s.dl == nil {
		return nil, errNoYtdlp
	}

	stop := s.keepAlive(ctx)
	defer stop()
	defer func() {
		s.mu.Lock()
		delete(s.lastProgress, string(requestID(ctx)))
		s.mu.Unlock()
	}()

	info, err := s.dl.info(ctx, videoID)
	if err != nil {
		return nil, err
	}
	title := s.fileTitle(ctx, videoID, info)
	if track != nil {
		return s.sendCaptions(ctx, videoID, title, info, *track, sink)
	}

	switch info.LiveStatus {
	case "is_live":
		return nil, newError(codeAccessDenied, "This live stream has not ended. Import it once it is over.")
	case "is_upcoming":
		return nil, newError(codeAccessDenied, "This video has not started yet.")
	case "post_live":
		return nil, newError(codeAccessDenied, "YouTube is still processing this live stream. Try again later.")
	}
	f, ok := pickAudio(info)
	if !ok {
		return nil, newError(codeAccessDenied, "YouTube offers no audio for this video.")
	}
	if f.Filesize > sink.MaxSize {
		return nil, newError(codeAccessDenied, "This file is larger than Orbuzo accepts.")
	}

	mime := mimeOf(f)
	body := s.dl.stream(ctx, videoID, f.FormatID, func(percent int) { s.progress(ctx, percent) })
	defer body.Close()
	size, err := sendToSink(ctx, sink, body, mime)
	if err != nil {
		return nil, err
	}
	return downloaded{FileName: title + "." + f.Ext, Mime: mime, Size: size}, nil
}

func (s *source) sendCaptions(ctx context.Context, videoID, title string, info *ytInfo, trackID string, sink *sinkSpec) (any, error) {
	track, found := findTrack(info, trackID)
	if !found {
		// The description may be older than the one the host listed the track from: ask again
		// once before saying the track is gone.
		s.dl.forget(videoID)
		fresh, err := s.dl.info(ctx, videoID)
		if err != nil {
			return nil, err
		}
		if track, found = findTrack(fresh, trackID); !found {
			return nil, newError(codeNotFound, "This caption track is not on YouTube any more.")
		}
	}

	text, err := s.fetchCaptions(ctx, track.url)
	if err != nil {
		s.dl.forget(videoID) // the next try asks yt-dlp for fresh links
		return nil, err
	}
	if int64(len(text)) > sink.MaxSize {
		return nil, newError(codeAccessDenied, "This file is larger than Orbuzo accepts.")
	}
	size, err := sendToSink(ctx, sink, bytes.NewReader(text), "text/vtt")
	if err != nil {
		return nil, err
	}
	name := title + "." + *track.Language
	if track.Generated {
		name += ".auto"
	}
	return downloaded{FileName: name + ".vtt", Mime: "text/vtt", Size: size}, nil
}

func findTrack(info *ytInfo, id string) (ytTrack, bool) {
	for _, t := range captionTracks(info) {
		if t.ID == id {
			return t, true
		}
	}
	return ytTrack{}, false
}

// fetchCaptions downloads a caption file from the link yt-dlp found for it.
func (s *source) fetchCaptions(ctx context.Context, link string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, newError(codeInternal, "yt-dlp gave a caption link this plugin cannot use.")
	}
	resp, err := s.yt.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, newError(codeCancelled, "Cancelled.")
		}
		logf("captions: %v", errors.Unwrap(err)) // not the link: it is signed
		return nil, errUnavailable()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		logf("captions: status %d", resp.StatusCode)
		return nil, newError(codeUnavailable, "YouTube did not send the captions. Try again.")
	}
	text, err := io.ReadAll(io.LimitReader(resp.Body, maxCaptionFile+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, newError(codeCancelled, "Cancelled.")
		}
		return nil, errUnavailable()
	}
	text = bytes.TrimPrefix(text, []byte("\xef\xbb\xbf"))
	switch {
	case len(text) > maxCaptionFile:
		return nil, newError(codeAccessDenied, "This caption file is too large.")
	case len(bytes.TrimSpace(text)) == 0:
		return nil, newError(codeUnavailable, "YouTube sent an empty caption file. Try again later.")
	case !bytes.HasPrefix(text, []byte("WEBVTT")):
		return nil, newError(codeInternal, "YouTube sent captions in a form this plugin does not read.")
	}
	return text, nil
}

// sendToSink PUTs body to the host's sink and returns how many bytes went. A body whose length is
// not known (a stream from yt-dlp) is sent chunked; the host still stops at the sink's limit.
func sendToSink(ctx context.Context, sink *sinkSpec, body io.Reader, mime string) (int64, error) {
	counted := &countingReader{r: body}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sink.URL, counted)
	if err != nil {
		return 0, newError(codeInvalidParams, "The app gave an address this plugin cannot use.")
	}
	if b, ok := body.(*bytes.Reader); ok {
		req.ContentLength = int64(b.Len())
	}
	req.Header.Set("Content-Type", mime)
	for k, v := range sink.Headers {
		req.Header.Set(k, v)
	}

	// The sink is on this computer; no timeout but the request's own.
	resp, err := http.DefaultClient.Do(req)
	if readErr := counted.failure(); readErr != nil {
		// yt-dlp failed part-way: say why it failed, not that the upload broke.
		var rerr *rpcError
		if errors.As(readErr, &rerr) {
			return 0, rerr
		}
		return 0, newError(codeInternal, "The file could not be read from YouTube.")
	}
	if err != nil {
		if ctx.Err() != nil {
			return 0, newError(codeCancelled, "Cancelled.")
		}
		logf("sending a file to the app failed: %v", errors.Unwrap(err)) // not the sink's address
		return 0, newError(codeInternal, "The file could not be sent to Orbuzo.")
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK, http.StatusNoContent:
		return counted.n, nil
	case http.StatusRequestEntityTooLarge:
		return 0, newError(codeAccessDenied, "This file is larger than Orbuzo accepts.")
	case http.StatusGone, http.StatusNotFound:
		return 0, newError(codeCancelled, "Cancelled.")
	default:
		logf("the app refused the file: status %d", resp.StatusCode)
		return 0, newError(codeInternal, "Orbuzo did not accept the file.")
	}
}

// countingReader counts bytes, and remembers a read error that was not the end of the file.
type countingReader struct {
	r   io.Reader
	n   int64
	mu  sync.Mutex
	err error
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if err != nil && err != io.EOF {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
	}
	return n, err
}

func (c *countingReader) failure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// keepAlive sends a progress notification now and every keepAliveEvery until stopped, so the host
// knows the download is alive while yt-dlp works before any bytes flow.
func (s *source) keepAlive(ctx context.Context) (stop func()) {
	done := make(chan struct{})
	notify := func() {
		if s.host != nil {
			_ = s.host.notify("progress", map[string]any{"request_id": requestID(ctx), "message": "Getting it from YouTube…"})
		}
	}
	notify()
	go func() {
		t := time.NewTicker(keepAliveEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				notify()
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

// progress reports how far a download is, at most once a second, and always at 100.
func (s *source) progress(ctx context.Context, percent int) {
	if s.host == nil {
		return
	}
	s.mu.Lock()
	key := string(requestID(ctx))
	last := s.lastProgress[key]
	due := percent == 100 || (percent > last.percent && time.Since(last.at) >= time.Second)
	if due {
		s.lastProgress[key] = progressMark{percent: percent, at: time.Now()}
	}
	if percent == 100 {
		delete(s.lastProgress, key)
	}
	s.mu.Unlock()
	if due {
		_ = s.host.notify("progress", map[string]any{"request_id": requestID(ctx), "percent": percent})
	}
}

type progressMark struct {
	percent int
	at      time.Time
}

// mimeOf is the media type of a downloaded format.
func mimeOf(f ytFormat) string {
	audioOnly := f.VCodec == "none" || f.VCodec == ""
	switch f.Ext {
	case "m4a":
		return "audio/mp4"
	case "webm":
		if audioOnly {
			return "audio/webm"
		}
		return "video/webm"
	case "mp4":
		if audioOnly {
			return "audio/mp4"
		}
		return "video/mp4"
	case "mp3":
		return "audio/mpeg"
	case "opus", "ogg":
		return "audio/ogg"
	}
	return "application/octet-stream"
}
