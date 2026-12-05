# HTTP API

Base path: `/api`. Request and response bodies are JSON except `stream` and artwork downloads. Authentication is `Authorization: Bearer <token>` when configured. Browser media endpoints also accept `?token=...`.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/health` | Liveness |
| GET | `/config` | Sources, conversion rules and shared settings |
| GET | `/home` | Bounded home sections |
| GET | `/browse` | Paginated collections and tracks |
| GET | `/library/version` | Current page invalidation version |
| GET | `/queue/query` | Ordered playback selection, maximum 500 IDs |
| POST | `/tracks/resolve` | Resolve metadata for at most 200 IDs |
| GET | `/playlists?type=all|normal|smart` | Filtered playlist summaries |
| POST | `/sources` | Add `{name, path, keep: [], ignore: []}` |
| PUT | `/sources/:id` | Update source name and path rules; root is immutable |
| DELETE | `/sources/:id` | Remove a source; preserve missing playlist entries |
| GET | `/scan` | `{running, processed, total, errors, finishedAt}` |
| POST | `/scan?force=true` | Full reread; omit `force` for incremental scan |
| PUT | `/tracks/:id/favorite` | `{favorite: true}` |
| POST | `/tracks/:id/played` | `{session, seconds, completed, seeked}` |
| GET | `/tracks/:id/stream?ruleSet=:id` | Original or selected conversion; HTTP ranges for completed files |
| GET | `/albums/:id/cover` | JSON artwork information from the first track; 404 when absent |
| GET | `/tracks/:id/cover` | JSON artwork information for this track; 404 when absent |
| GET | `/artwork/:revision` | Immutable image bytes shared by all references to the same content |
| GET | `/tracks/:id/lyrics` | `{lyrics: "..."}` |
| DELETE | `/recent` | Clear last-played timestamps without resetting counts |
| POST | `/playlists` | Create ordinary or smart list |
| PUT | `/playlists/:id` | Rename or edit smart rules/sort |
| DELETE | `/playlists/:id` | Delete only the playlist |
| POST | `/playlists/:id/items` | `add`, `remove`, `move`, `clean` |
| GET | `/capabilities` | Scanned formats and supported conversion options |
| POST | `/rule-sets` | Create `{name, rules}` |
| PUT | `/rule-sets/:id` | Edit a rule set |
| DELETE | `/rule-sets/:id` | Delete a rule set |
| GET | `/cache` | `{used, limit, pending, active}` in bytes/counts |
| PUT | `/cache` | `{limit: 5368709120}` |
| DELETE | `/cache` | Clean inactive entries; mark active work pending |
| GET | `/outputs` | AirPlay 1 / 2 output devices; select at most one |
| GET | `/remote` | Actual remote player, queue/index and sleep timer |
| POST | `/remote` | Remote playback command |

## Browse query

```json
{
  "section": "tracks",
  "search": "",
  "rule": {
    "mode": "any",
    "rules": [
      {"mode": "all", "rules": [
        {"field": "genre", "op": "contains", "value": "Jazz"},
        {"field": "year", "op": "gte", "value": 2020}
      ]},
      {"field": "favorite", "op": "eq", "value": true}
    ]
  },
  "sort": "addedAt",
  "desc": true,
  "page": 1,
  "pageSize": 50
}
```

Send this JSON as the URL-encoded `query` parameter of `GET /browse`. Page sizes are 1–100. Use `section:"playlists"` and `detail:"<playlist ID>"` to evaluate smart rules or retain ordinary playlist order, including missing entries. The response includes page metadata and collection groups as described below.

Operators: `contains`, `eq`, `ne`, `gt`, `gte`, `lt`, `lte`. Supported fields include `title`, `artist`, `album`, `albumArtist`, `genre`, `year`, `duration` (seconds), `favorite`, `playCount`, `addedAt` (Unix milliseconds), `disc`, `number`, `bitrate` (kbps), `sampleRate` (Hz), `format`, and `tag:<name>`.

Folder example:

```json
{"field":"folder","op":"eq","sourceId":"source-id","value":"Jazz/Live","recursive":false}
```

`ne` excludes that exact range. `value: ""` means the source root. Missing folders remain in stored rules rather than silently broadening the filter.

## Playlist examples

```json
{"name":"Evening","smart":false}
```

```json
{"name":"Recent jazz","smart":true,"rule":{"field":"genre","op":"contains","value":"Jazz"},"sort":"addedAt","desc":true}
```

Item operations:

```json
{"action":"add","ids":["track-a","track-b"]}
```

```json
{"action":"move","ids":["track-b"],"position":1}
```

`add` is all-or-nothing. `remove` takes IDs. `clean` removes only missing entries. Smart playlists reject manual edits.

## Conversion rule example

```json
{
  "name":"Portable",
  "rules":[{
    "format":"flac",
    "bitrateOp":"gt","bitrate":320,
    "sampleRateOp":"","sampleRate":0,
    "codec":"mp3","outputBitrate":192,"outputSampleRate":44100
  }]
}
```

Empty match fields are unrestricted. Opus output uses 48000 Hz. FLAC/WAV do not apply a lossy bitrate setting. Query `/capabilities` before rendering available outputs.

## Remote commands

Examples:

```json
{"action":"outputs","outputs":["speaker-id"]}
```

```json
{"action":"start","ids":["track-a","track-b"],"index":0,"gainContext":"album"}
```

```json
{"action":"timer","deadline":1893456000000,"finish":true}
```

`deadline` is absolute Unix milliseconds. `{action:"timer",deadline:0,finish:true}` means end of current track; `finish:false` with zero cancels. Other actions: `play`, `pause`, `stop`, `next`, `previous`, `select` (zero-based `index`), `seek` (`position` in milliseconds), `volume` (0–100), `repeat` (`off`/`all`/`single`), `shuffle`, `local`, `append` (`ids`, zero-based insertion `position`), `move` (`index`, `position`), `remove` (`index`), `clear`, and `pair` (`outputId`, `pin`).

## Page-based clients

Modern clients do not request `/library` or `/library/changes`, including at startup.

- `GET /config`: sources, conversion rules, and shared settings. Tracks, playlists and folder timestamp maps are omitted.
- `GET /library/version`: `{version: "opaque revision"}` for lightweight change detection. A changed revision invalidates page caches, not a full-library download.
- `GET /home`: `{recent, frequent, unheard, artists, total}`. Each section contains at most eight entries. Unheard selection is stable while the library is unchanged.
- `GET /browse?query=<URL-encoded JSON>`: server-filtered, sorted and paginated tracks or collection groups.
- `GET /queue/query?query=<URL-encoded JSON>`: `{ids: [...], limit: 500}`. Ignores page/pageSize and returns up to 500 playable IDs in selection order. With no `start`, or a `start` in the first 500, returns the first 500. For a later `start`, returns the 500 ending at that track. Clients start playback at the selected ID within the returned queue; shuffle chooses a random index in the initial window without reordering it. An absent start track returns 404. Missing files are excluded. Manual queue additions are not subject to this automatic loading limit.
- `POST /tracks/resolve` with `{ids: [...]}`: `{items: [...]}` in requested order, at most 200 IDs. Queue clients resolve only the server-limited selection in batches of at most 200, preserving the returned order.
- `GET /playlists?type=all|normal|smart`: list metadata and rules without ordered track IDs, suitable for pickers.

Browse query fields are `section`, `detail`, `preset`, `search`, `rule`, `sort`, `desc`, `page`, `pageSize`, `albums`, `disc`, and `recursive`. Sections are `tracks`, `albums`, `artists`, `genres`, `folders`, `favorites`, `recent`, and `playlists`. `detail` is a collection ID; folders use `sourceId|relative/folder`. Presets are `recentlyAdded`, `topTracks`, `topArtists`, and `unheard`. Pages start at one, default to 50 entries, and allow sizes 1–100. Artist/genre details can request album groups with `albums:true`; folder queue requests can include descendants with `recursive:true`.

Genre groups expose the database `genres.id` as `id` and the display name as `name`. Genre detail and queue queries require this ID in `detail`; genre names are no longer accepted as identifiers. The synthetic `__unknown__` group represents tracks without genre tags and has no database entity. Album detail responses include `genres: [{id, name}]` when tags exist, merged across all available album tracks independently of pagination, disc selection, and filters. Genre detail headings remain display names, including when search returns no tracks.

Browse responses include `items`, `groups`, `folders`, `total`, `trackCount`, `libraryCount`, `page`, `pageSize`, `heading`, `artist`, `year`, and `discs`. Album detail includes `cover`; playlist detail includes metadata in `playlist`. Group previews contain at most four tracks. Lyrics are fetched separately. Filtering precedes pagination; ordinary playlist order is retained.

Configuration, home, browse, version and playlist-list responses expose content ETags. Send `If-None-Match` to receive a bodyless 304 when unchanged. Responses use `Cache-Control: private, no-cache`; clients show their persisted page immediately and revalidate in the background. Cache keys must include the server, account/token and complete query. The server caches at most 120 page representations and 20 MB; committed library changes invalidate their revision. Authentication is checked on every request, including cache hits. Old `/library`, `/library/changes`, `/tracks/query`, and `/playlists/memberships` routes are removed (404, or 405 when the path matches another method). There is no compatibility fallback. Upgrade server and clients together.

### Actual playback audio information

`GET /tracks/{id}/audio-info` uses the same authentication and query parameters as
`GET /tracks/{id}/stream`: `ruleSet`, and for remote audio previews `output=airplay`, `gain`,
`preamp`, `protect`. Clients must send the same values used for playback. Auto gain
must first be resolved to `track` or `album`, as for streaming. The response is:

```json
{
  "trackId": "track-id",
  "revision": "track-revision",
  "audioIdentity": "sha256-identity",
  "transcoded": true,
  "source": {
    "codec": "flac", "container": "flac", "sampleRate": 96000,
    "channels": 2, "bitDepth": 24, "duration": 240,
    "bitrate": 2500000, "bitrateKind": "estimatedAverage",
    "bitrateSource": "containerSize"
  },
  "output": {
    "codec": "aac", "container": "aac", "sampleRate": 44100,
    "channels": 2, "duration": 240,
    "bitrate": 257000, "bitrateKind": "average",
    "bitrateSource": "audioStream"
  }
}
```

Numbers above are illustrative. `source` describes the original file; `output`
describes the actual file served for these playback parameters. A nonmatching
conversion rule leaves `transcoded=false`. Remote audio previews always normalize to stereo 44.1 kHz/16-bit WAV and include ReplayGain. This endpoint may generate the converted file, reusing the same
conversion cache and lock as streaming; it does not download audio to the client.
It probes actual bytes with ffprobe, never presents configured target bitrate as
actual bitrate. Unknown numeric fields are omitted. `sampleRate` is Hz; `bitrate`
is **bits per second**, unlike any existing library fields expressed in kbps.
`bitDepth` is reported for PCM/lossless codecs only, not the decoder sample format
of lossy audio. `average` means the audio stream's reported bitrate;
`estimatedAverage` is inferred from full container size / duration and includes
container overhead and embedded artwork. Neither indicates an instantaneous
bitrate or proves CBR. Clients should label estimates accordingly.

Responses use `Cache-Control: private, no-store`. Clients may persist the metadata
with their matching local audio cache and retain `revision` and `audioIdentity`
to distinguish outputs. An older local audio file must retain its saved metadata,
not be relabeled with a new server response after rules change. Missing tracks
return 404; failed conversion/probing returns 422 without speculative metadata.
This endpoint describes server audio bytes, not the final hardware/AirPlay output
format after device-side resampling.

`GET /remote` also includes `audioParameters: {ruleSet, gain, preamp, protect}`
from the server's saved remote queue, including responses that omit an unchanged
queue. Clients should use these values with `output=airplay` for remote audio
information, not their local playback preferences.

### Native AirPlay playback

The server continuously browses IPv4 AirPlay 1 / 2 services using mDNS. `GET /outputs` reads the in-memory device list and returns
`{outputs: [{id, name, address, port, endpoints?, type, selected, requires_auth, unsupported_reason?}], protocols: ["airplay1", "airplay2"], maxSelected: 1}`.
When present, `endpoints` lists the advertised IPv4 endpoints for the selected protocol as `address:port` strings in connection order. The existing `address` and `port` fields identify the first choice. The server prioritizes directly connected LAN subnets and tries the next endpoint if session setup fails. The list can be empty during initial discovery. Goodbye announcements and record expiry remove departed receivers.

`POST /remote` keeps the queue/transport actions above. `outputs` accepts zero or one ID; multiple IDs are rejected with 400. Selecting the current output again preserves the playback session, queue, position and timers. Discover outputs before selecting one. `pair` is a two-step operation: send `{action:"pair", outputId:"...", pin:""}` to start, then send the same command with the displayed PIN within two minutes. Credentials are stored only on the server. A disconnected client does not cancel the server's active playback.

`start` validates tracks and stores the local queue; connection/decoding then proceed asynchronously. Inspect `GET /remote` for `player.state` (`loading`, `play`, `pause`, `stop`) and `error`. `play` is the scheduled audible timeline, not a hardware acknowledgement. Authentication, transport and decoder failures leave the queue paused with an error. A short pause, replay, manual track selection or replacement playing queue can reuse a flushed session on the same output. Seeking to a nonzero position recreates the session. There is no automatic reconnect loop.

When AirPlay is enabled, `GET /remote` reports `configured:true`, meaning the native implementation is available, not that a receiver is connected. It adds `protocol:"airplay1"` or `protocol:"airplay2"` according to the selected output (defaults to AirPlay 2 without an output), `outputId`, and `transportFormat:{codec:"alac",sampleRate:44100,bitDepth:16,channels:2}`. Queue metadata is omitted when the supplied `queueVersion` matches. `playedIds` is always included and contains track IDs visited in the current playback round (including the current track), in both sequential and shuffle modes. It records selections/starts, not completed listens. Clients show the current track separately. Replacing/clearing the queue, changing shuffle mode, or advancing into a new repeat-all round resets this set. Existing `audioParameters` contains `ruleSet:""` plus the effective gain settings.

With `HARMONIA_DISABLE_AIRPLAY=true`, `GET /remote` returns `{configured:false, player:{state:"stop"}, queue:[]}` and `GET /outputs` returns `{outputs:[], protocols:[], maxSelected:0}` without discovery. `POST /remote` returns HTTP 503 with an explanatory error for all commands. `/capabilities` reports `airplay:false`, `airplayProtocols:[]`, and `airplayMaxOutputs:0`. Authentication rules remain unchanged.

Remote playback ignores the client's `ruleSet`: source audio is converted once to the shared normalized WAV cache. Native playback reads PCM directly from this cache, with ReplayGain already applied, and seeks by sample offset. On a cache miss, decoding and new receiver setup run concurrently. Native playback reads samples as FFmpeg produces them, and sequential playback prefetches the next track. `/tracks/{id}/stream?output=airplay` and the corresponding `audio-info` describe a normalized WAV preview with the same PCM format/gain, not the encrypted ALAC wire stream. Local conversion rules are unchanged.

The previous external-backend URL configuration, conversion-rule setting and settings endpoint have been removed. Old database settings are ignored. `remote.json` queue entries remain readable; external queue item IDs are ignored. Restart restores paused state without a network connection or an armed sleep timer.

Selecting an output stops the previous playback, preserves the queue, resets
position and sleep timers, and reads the selected receiver's volume without
sending RECORD or audio. `player.volume` is 0–100 or null when unreadable;
clients must not show an old output's volume for null. A temporary control/timing
SETUP may be needed to read initialVolume and is torn down immediately.
Starting playback preserves the receiver volume unless the user explicitly set
one while stopped. `stop` retains the queue and resets position to zero.

Discovery merges `_airplay._tcp` and `_raop._tcp` services by device ID and prefers
AirPlay 2. `type` identifies the selected protocol. Unsupported services
remain visible with `unsupported_reason`. They cannot be selected or paired;
clients should show the reason and disable their controls. Discovery includes
receivers running on the same IPv4 host using multicast loopback.

AirPlay 1 supports UDP ALAC with plaintext or RSA/AES encryption. Legacy PIN,
password and FairPlay-only modes are not supported; `pair` applies to AirPlay 2.
When AirPlay is enabled, the capabilities response exposes `airplayProtocols:["airplay1","airplay2"]`; disabling it returns an empty list.

### Server ReplayGain settings

AirPlay uses server-owned ReplayGain preferences, persisted in `playback-settings.json` independently of client-local playback preferences. `GET /remote` includes `replayGain: {gain, preamp, protect}` even when queue metadata is omitted. `gain` is `off`, `auto`, `track`, or `album`; `preamp` is -30 through +30 dB. Defaults are off, 0 dB, and clipping protection enabled. Existing installations retain the last saved remote gain values on upgrade.

Save with `POST /remote` and `{action:"gain", gain:"auto", preamp:0, protect:true}`. All clients share these server settings. Playback `start` commands ignore client `gain`, `preamp`, and `protect` fields; only `gainContext` (track/album) supplies context for the server's automatic mode. `audioParameters.gain` reports the resolved mode for the current selection. Changing settings during playback restarts the stream at its current position without resetting the queue, shuffle round, or listening session. Paused playback stays paused. Client-local preference changes do not affect AirPlay.

### Independent playback modes and failure policy

AirPlay repeat/shuffle are server-owned persistent playback state. Clients read them when selecting server output and never copy local modes into the server implicitly. Explicit remote repeat/shuffle controls still update these server modes. Returning to local output restores the client's separately saved local modes. Playback commands omit `ruleSet`; it remains ignored for legacy clients.

`GET /remote` includes `failure: "stop" | "skip"`. Save it with `POST /remote` and `{action:"failure", failure:"skip"}`. Default is `stop`. Skip handles missing/unreadable sources and audio decode failures, bypasses single repeat for the failed track, and never retries a failed track during the same consecutive failure sequence. All candidates failing stops playback even with repeat-all/shuffle. Successful track completion or an explicit playback/navigation command clears that failure sequence. Receiver, pairing and transport errors still stop playback; changing tracks cannot fix the output connection. Timer/end-of-track stop requests take precedence over skipping.

### Independent server playback settings API

`GET /playback-settings` and `PUT /playback-settings` are available even when AirPlay is disabled or no receiver is configured. Both use `{gain:"off"|"auto"|"track"|"album", preamp:-30..30, protect:boolean, failure:"stop"|"skip"}`. PUT validates and atomically persists the entire group to `playback-settings.json`; invalid input changes nothing. This file is authoritative on restart. Existing `remote.json` settings are migrated when readable and no independent settings file exists. The legacy remote gain/failure commands update the same settings for compatibility. If playback is active, changed gain is applied once while preserving its queue and position; receiver errors are reported in playback status and do not prevent saving settings.

## Artwork metadata

Tracks, album/artist groups and collection detail responses contain `artwork: {"url":"/api/artwork/<sha256>","revision":"<sha256>"}` or `artwork:null`. Clients use the supplied URL directly and attach their token for image requests; no per-item cover lookup is needed. Track responses also include `albumArtwork` for album previews. The explicit track/album cover endpoints return the same `{url,revision}` object, with revalidation caching. Only `/artwork/:revision` returns image bytes and immutable cache headers. No old binary-cover response is supported.

All selections come from stored metadata. Track images follow directory/disc-directory/embedded rules; album images come only from the first non-missing track in disc/track/ID order (unknown numbers last). Artist images come from the first album with artwork in stable album-ID order, independently of list filtering and pagination. Shared content has the same URL across these responses. Filesystem changes become visible after a successful scan.

Artist groups likewise expose database `artists.id` values. Artist detail and queue queries accept IDs only (except the synthetic `__unknown__` group). Album pages and groups expose `artists: [{id, name}]` for their displayed album artist, and track responses expose `artists: [{id, name}]` for track artists. Clients use these IDs for navigation while displaying names. Web and iOS page cache schemas are version 3 to invalidate name-based identifiers.

### Binary waveforms

GET /tracks/{id}/waveform returns application/octet-stream: byte 0 is format/algorithm version 1, followed by 512 unsigned 16-bit little-endian peaks (0–1000), totaling 1025 bytes. Unknown versions or invalid lengths/peaks must be rejected. ETag includes the waveform version and track revision; the payload has no revision field.

Server cache files under waveforms use exactly 64 lowercase hexadecimal characters: the 32-character track ID followed by its 32-character revision, with no separator or extension. Files contain the same binary payload as the API. After successful scans, cleanup enumerates 200 files per batch and queries matching track IDs in the database. Missing/deleted tracks, obsolete revisions, invalid filenames (including old JSON and temporary files) are removed. Failed/cancelled scans or source errors skip cleanup. Cleanup does not read audio files or waveform bodies; payload validation and regeneration happen when requested. Directories are not traversed.
