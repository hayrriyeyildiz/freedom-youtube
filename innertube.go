package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"
)

// innertube talks to YouTube's own JSON API — the one the youtube.com website calls from the
// browser. It is not a published API, so everything it returns is read defensively (extract.go).
//
// This source plugin only uses the calls a logged-out visitor's browser makes to look around a
// channel: resolve an address, open a page, scroll for more, open a watch page.
type innertube struct {
	base string // https://www.youtube.com; a test server in tests
	http *http.Client

	mu sync.Mutex
	hl string // the language pages are asked for in (languages.go)
}

const (
	clientName    = "WEB"
	clientVersion = "2.20261002.00.00"

	// The protocol gives most requests 30 seconds. Fail before that, with our own message.
	requestTimeout = 25 * time.Second

	// A channel page is a few hundred KB. Anything far past that is not a page.
	maxResponse = 32 << 20
)

func newInnertube() *innertube {
	return &innertube{
		base: "https://www.youtube.com",
		http: &http.Client{Timeout: requestTimeout},
		hl:   defaultLanguage,
	}
}

// setLanguage sets the language YouTube's pages come back in: titles where the channel or YouTube
// translated them, and every label, date and count.
func (c *innertube) setLanguage(hl string) {
	c.mu.Lock()
	c.hl = hl
	c.mu.Unlock()
}

func (c *innertube) language() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hl
}

// resolveURL turns a youtube.com address (@handle, /c/name, /user/name) into the page it opens.
func (c *innertube) resolveURL(ctx context.Context, address string) (map[string]any, error) {
	return c.post(ctx, "navigation/resolve_url", map[string]any{"url": address})
}

// browse opens a page: a channel (UC…), one of its tabs (params), or a playlist (VL…). query is
// for a channel's own search tab.
func (c *innertube) browse(ctx context.Context, browseID, params, query string) (map[string]any, error) {
	body := map[string]any{"browseId": browseID}
	if params != "" {
		body["params"] = params
	}
	if query != "" {
		body["query"] = query
	}
	return c.post(ctx, "browse", body)
}

// searchPage opens YouTube's search results for query. params is the opaque filter/sort value
// from a search address's "sp" parameter, if it had one.
func (c *innertube) searchPage(ctx context.Context, query, params string) (map[string]any, error) {
	body := map[string]any{"query": query}
	if params != "" {
		body["params"] = params
	}
	return c.post(ctx, "search", body)
}

// searchMore fetches the next part of a search results page. Search continuations use the search
// endpoint, not browse.
func (c *innertube) searchMore(ctx context.Context, token string) (map[string]any, error) {
	return c.post(ctx, "search", map[string]any{"continuation": token})
}

// more fetches the next part of a page, from a continuation token the previous part gave.
func (c *innertube) more(ctx context.Context, token string) (map[string]any, error) {
	return c.post(ctx, "browse", map[string]any{"continuation": token})
}

// watchPage fetches what a video's watch page shows around the player: title, channel, date,
// description.
func (c *innertube) watchPage(ctx context.Context, videoID string) (map[string]any, error) {
	return c.post(ctx, "next", map[string]any{"videoId": videoID})
}

func (c *innertube) post(ctx context.Context, endpoint string, body map[string]any) (map[string]any, error) {
	body["context"] = map[string]any{
		"client": map[string]any{
			"clientName":    clientName,
			"clientVersion": clientVersion,
			"hl":            c.language(),
			"gl":            "US",
		},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/youtubei/v1/"+endpoint+"?prettyPrint=false", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "freedom-youtube/"+version)

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, newError(codeCancelled, "Cancelled.")
		}
		logf("%s: %v", endpoint, err)
		return nil, errUnavailable()
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusBadRequest:
		// YouTube answers 404 for an unknown @handle, and 400 for a playlist id it does not know.
		logf("%s: status %d", endpoint, resp.StatusCode)
		return nil, newError(codeNotFound, "YouTube has nothing at this address.")
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		logf("%s: status %d", endpoint, resp.StatusCode)
		return nil, errUnavailable()
	default:
		logf("%s: status %d", endpoint, resp.StatusCode)
		return nil, newError(codeAccessDenied, "YouTube refused the request.")
	}

	var out map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(&out); err != nil {
		if ctx.Err() != nil {
			return nil, newError(codeCancelled, "Cancelled.")
		}
		logf("%s: reading the answer: %v", endpoint, err)
		return nil, errUnavailable()
	}
	return out, nil
}

func errUnavailable() *rpcError {
	return newError(codeUnavailable, "YouTube is not answering. Try again in a moment.")
}
