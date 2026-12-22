package main

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// What a source shows: one channel, one playlist, or one video.
type targetKind int

const (
	kindChannel targetKind = iota + 1
	kindPlaylist
	kindVideo
)

// target is the thing the source's address points at, once known. id is a channel id (UC…), a
// playlist id (PL…) or a video id.
type target struct {
	kind targetKind
	id   string
}

// address is the user's address after a first look, before any network. Either target is known
// already, or resolve holds a youtube.com address that YouTube itself must turn into a channel id
// (@handle, /c/name, /user/name).
type address struct {
	target  target
	resolve string
}

var (
	videoIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
	playlistIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{10,64}$`)
	channelIDPattern  = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)

	errNotYouTube = errors.New("not a YouTube address")
)

// parseAddress reads a channel, playlist or video address as people paste them: with or without
// https://, www. or m., a bare @handle, a youtu.be short link, a Shorts or live link.
func parseAddress(raw string) (address, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return address{}, errNotYouTube
	}
	if strings.HasPrefix(raw, "@") {
		raw = "https://www.youtube.com/" + raw
	} else if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return address{}, errNotYouTube
	}
	host := strings.ToLower(u.Hostname())
	for _, prefix := range []string{"www.", "m.", "music."} {
		host = strings.TrimPrefix(host, prefix)
	}
	segs := strings.FieldsFunc(u.Path, func(r rune) bool { return r == '/' })
	query := u.Query()

	switch host {
	case "youtu.be":
		if len(segs) > 0 && videoIDPattern.MatchString(segs[0]) {
			return address{target: target{kindVideo, segs[0]}}, nil
		}
		return address{}, errNotYouTube
	case "youtube.com", "youtube-nocookie.com":
	default:
		return address{}, errNotYouTube
	}
	if len(segs) == 0 {
		return address{}, errNotYouTube
	}

	switch first := segs[0]; {
	case first == "watch":
		if v := query.Get("v"); videoIDPattern.MatchString(v) {
			return address{target: target{kindVideo, v}}, nil
		}
	case first == "shorts" || first == "live" || first == "embed" || first == "v":
		if len(segs) > 1 && videoIDPattern.MatchString(segs[1]) {
			return address{target: target{kindVideo, segs[1]}}, nil
		}
	case first == "playlist":
		if list := query.Get("list"); playlistIDPattern.MatchString(list) {
			return address{target: target{kindPlaylist, list}}, nil
		}
	case first == "channel":
		if len(segs) > 1 && channelIDPattern.MatchString(segs[1]) {
			return address{target: target{kindChannel, segs[1]}}, nil
		}
	case strings.HasPrefix(first, "@") && len(first) > 1:
		// A channel's tab (/@name/videos) is still the channel.
		return address{resolve: "https://www.youtube.com/" + url.PathEscape(first)}, nil
	case (first == "c" || first == "user") && len(segs) > 1:
		return address{resolve: "https://www.youtube.com/" + first + "/" + url.PathEscape(segs[1])}, nil
	}
	return address{}, errNotYouTube
}
