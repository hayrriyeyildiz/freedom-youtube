// Command youtube is Orbuzo's YouTube source plugin. A source made from it shows one YouTube
// channel, one playlist, one video or one search in Orbuzo's Sources panel.
//
// It speaks the Orbuzo source protocol, version 1 (docs/source-protocol.md in the Orbuzo
// repository): JSON-RPC 2.0 over stdin and stdout, logs on stderr. It reads YouTube through the same
// JSON API the youtube.com website uses, and needs no API key or sign-in. Like every source plugin,
// it never touches the user's files.
package main

import (
	"context"
	"fmt"
	"os"
)

// version is set at build time with -ldflags "-X main.version=…".
var version = "0.2.0-dev"

func main() {
	dl := findYtdlp()
	if dl == nil {
		logf("yt-dlp is not in this plugin's folder: videos can be browsed, not downloaded")
	}
	s := newSource(newInnertube(), dl)
	c := newConn(os.Stdin, os.Stdout, s.handle)
	s.host = c

	// serve returns when the host closes stdin — after `shutdown`, or because the host is gone.
	// Either way, it is time to exit.
	if err := c.serve(context.Background()); err != nil {
		logf("stopped reading: %v", err)
		os.Exit(1)
	}
}

// logf writes one line to stderr, which the host keeps in a local log file. It never gets the
// source's address, search queries, titles or descriptions: the log may end up attached to a bug
// report.
func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "youtube: "+format+"\n", args...)
}
