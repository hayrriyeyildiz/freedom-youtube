# YouTube — a source plugin for Orbuzo Desktop

Shows one YouTube channel, playlist, video or search in Orbuzo's Sources panel. It speaks the Orbuzo
source protocol, version 1 (`docs/source-protocol.md` in the Orbuzo repository). The protocol's
reference implementation is the DLNA plugin, in its own repository.

## What a source shows

A source has two settings: an address, and the language its titles are in. What the source shows
depends on what the address points at:

| Address | The source shows |
|---|---|
| A channel — `youtube.com/@name`, `/channel/UC…`, `/c/name`, `/user/name`, or just `@name` | Folders **Videos**, **Shorts**, **Shows** and **Playlists**. A tab the channel does not have is left out. Shows and Playlists hold one folder per show or playlist, and those hold the videos. |
| A playlist — `youtube.com/playlist?list=…` | The playlist's videos |
| A video — `watch?v=…`, `youtu.be/…`, `/shorts/…`, `/live/…` | That one video |
| A search — `youtube.com/results?search_query=…` | The search's videos and Shorts. Playlist and channel results are left out. A filter/sort `sp` parameter is passed to YouTube. |

Search works too. In a channel source, it is the channel's own search. In a playlist, video or
search source, it matches titles of what the source lists.

### Titles in

YouTube shows a title in the viewer's language when the channel, or YouTube itself, has translated
it, and as the channel wrote it otherwise. **Titles in** picks that language for the source; it is
English unless changed, as it was before the setting existed. To see a Russian channel's own titles,
pick Русский.

Downloaded files are named after the title as listed, so a file is in the same language as the row
the user clicked. yt-dlp is not asked for the title: it always gives the original, even when the
listing shows YouTube's translation.

YouTube's pages come in the chosen language too, labels, dates and counts included. Counts ("6
videos", "6 видео") are read in any language. Dates are read only from English pages; in a source
with another language, a video's date comes from yt-dlp when it is looked at.

## Downloading: yt-dlp

Browsing needs nothing extra. **Importing needs [yt-dlp](https://github.com/yt-dlp/yt-dlp)**, the
open-source YouTube downloader (Unlicense), in this plugin's folder. `build.sh` puts it there:

```text
source-type.exe
yt-dlp.exe      from https://github.com/yt-dlp/yt-dlp/releases — check it against SHA2-256SUMS
deno.exe        recommended: yt-dlp needs a JavaScript runtime to read YouTube's player
                (node.exe or bun.exe work too)
```

Only this folder is looked in, not `PATH`: a source plugin uses nothing on the computer outside its
own folder, so it keeps working when source plugins are sandboxed. If Deno, Node or Bun is there
too, yt-dlp is told to use it (`--js-runtimes deno:<path>`, in that order); otherwise yt-dlp looks
for a runtime itself. Keep yt-dlp up to date: YouTube changes, and yt-dlp follows.

Without yt-dlp, videos are listed with no `caps`, so the app shows them greyed out, and `download`
says yt-dlp is missing.

With it:

| Call | What happens |
|---|---|
| `getItems` | Videos are listed with `stt` and `cc` — a guess, as the protocol allows; almost every video has YouTube's automatic captions. |
| `getItem` | `yt-dlp --dump-single-json` says exactly: `stt` if there is audio and it is not a live stream, `cc` if there are captions. Also the length and the spoken language. The answer is kept for 20 minutes. |
| `getCaptions` | The channel's own captions, its language first, then YouTube's automatic captions of the speech, as WebVTT. A dubbed video has automatic captions for each voice: the original speech comes first, the dub's is marked "of the dub". The spoken language is the one whose audio YouTube marks "original", not yt-dlp's `language`, which can be the dub's. Machine translations and live chat are left out. The list comes out the same on every call, and a track not found at download is looked for once more in a fresh answer. |
| `download` with a track | The caption file, from the link yt-dlp found, checked to be WebVTT. |
| `download` | The smallest audio-only format that is enough for speech (≥ 45 kbit/s, m4a on a tie, the original language of a dubbed video, no volume-levelled copy). yt-dlp writes it to stdout, and it goes straight into the sink as a chunked `PUT`. Nothing is saved on the way. If yt-dlp fails part-way, the upload is cut off, so the host never keeps half a file. |

yt-dlp's progress lines become `progress` notifications. A keep-alive goes every 15 seconds while
yt-dlp works before bytes flow. yt-dlp's errors become plain sentences: private, members-only,
age-restricted, removed, not started yet, or "YouTube wants to check this computer is not a robot".

Downloading from YouTube with a tool like yt-dlp is against YouTube's terms of service. It is the
user's choice to install yt-dlp.

## How it reads YouTube

YouTube's published Data API needs an API key, and has no Shorts or Shows. So this source plugin
uses the JSON API that the youtube.com website calls from the browser (`/youtubei/v1/…`). It makes
only the calls a logged-out visitor's browser makes to look around: turn an address into a channel,
open a tab, playlist or search, scroll for more, open a watch page. No API key, no sign-in.

That API is not published, and it changes. So `extract.go` does not follow fixed paths. It walks
each page and picks out the card types it knows by name, old and new, wherever they sit. When
YouTube changes shape:

1. Save the new answer in `testdata/` (gzipped JSON, with `responseContext` removed).
2. Watch the test fail.
3. Fix `extract.go`.

## Ids

| Id | What |
|---|---|
| `ch:<channel id>:<tab>` | a channel's tab: `videos`, `shorts`, `shows` or `playlists` |
| `pl:<playlist id>` | a playlist, under the playlists tab |
| `show:<playlist id>` | a show, under the shows tab — on YouTube, a show is a playlist |
| `v:<video id>` | a video, wherever it is listed |

All are built from YouTube's own ids, so they stay the same across restarts. A video has the same id
in every folder and every source it appears in, including search results, so the app knows it has
imported it already.

The protocol wants an id to name one thing for good, across all sources. Until 0.2.0 a tab's id was
just `videos`, the same for every channel; now it holds the channel. **Never change the format of
`v:`, or the plugin's own id, `freedom.youtube`**: the app finds imported files and saved sources by
them, and would lose every "in library" mark.

Cursors are `offset.token`: YouTube's own continuation token, and how far into that page the host
has got. A listing reads up to three YouTube pages to fill the host's page, which also finds the end
of a short playlist. YouTube marks every playlist page with "load more", even when nothing follows.

## Build

**Ready-to-install zips, for Windows and Mac:**

```bash
./build.sh                    # windows-amd64, windows-arm64 and darwin-universal (every Mac)
./build.sh windows-amd64      # just the ones named
VERSION=1.2.3 ./build.sh      # set the version (default 0.3.0)
```

It tests, then for each platform builds the program, downloads the pinned yt-dlp and Deno from
their GitHub releases, checks them against the checksums their projects publish, and puts it all,
with their licenses, in `build/<platform>/`. It packs that folder at the top level of
`dist/freedom-youtube_<version>_<platform>.zip`, which is what the app installs, and writes
`dist/orbuzo-source-plugin.json` with each zip's SHA-256.

**One Mac build for every Mac.** `darwin-universal` holds universal programs: each file carries an
Apple silicon and an Intel version, and the Mac starts the one for its processor. yt-dlp ships that
way. Our program and Deno come one per processor, so the script joins the two halves the way
Apple's `lipo` does, copying each unchanged, so each keeps its signature. The cost is size: Deno is
about 80 MB per processor. The script checks each Mac program has the versions it should, and that
the Apple silicon version is signed — Apple silicon will not start an unsigned program.

To update yt-dlp, change `YTDLP_VERSION` in `build.sh` and run it again.

**Releasing:** push a tag such as `v0.2.0`. The release workflow runs the tests, builds the three
zips and the manifest, checks the programs report the right id and version, adds a build provenance
attestation, and publishes a GitHub release with the zips and `orbuzo-source-plugin.json`.

**Installing:** in Orbuzo Desktop, open **Sources › Plugins…**, choose **Install from this
computer**, and pick the zip for this computer (or install from the latest release). If an older
version is installed, the app asks to replace it; sources, settings and "in library" marks stay.
**Roll back** brings the old one back.

**Installing by hand:** unpack the zip into the app's plugins folder, or point the app at another
folder with `ROBOLIB_SOURCE_TYPES_DIR`.

| System | Plugins folder |
|---|---|
| Windows | `%LOCALAPPDATA%\Orbuzo\plugins\` |
| macOS | `~/Library/Application Support/Orbuzo/plugins/` |

On a Mac, a zip downloaded with a browser and unpacked by hand is marked "from the internet", and
macOS blocks its programs until the mark is removed:

```bash
xattr -dr com.apple.quarantine ~/Library/Application\ Support/Orbuzo/plugins/youtube
```

Our `source-type` is signed ad hoc (Go does that), not by a registered Apple developer. Deno is
signed by its makers.

**Just the program:**

```bash
go test ./...      # runs a fake yt-dlp (the test program itself); no network, no real yt-dlp
go build -o source-type .                                            # macOS, Linux
GOOS=windows GOARCH=amd64 go build -trimpath -o source-type.exe .    # Windows
```

## License

[MIT](LICENSE)
