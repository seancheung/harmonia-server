# Harmonia Server

A private, single-user music library server built with Go and SQLite. This directory is a standalone repository: all build commands, Docker contexts and GitHub Actions paths start here. It does not depend on a parent workspace or the web player's source code.

Repository: [seancheung/harmonia-server](https://github.com/seancheung/harmonia-server). Companion player: [seancheung/harmonia-web-player](https://github.com/seancheung/harmonia-web-player).

## Relational database reset

This revision uses a new relational schema and intentionally does not migrate the previous single-row library database. Deploy with a fresh database and rescan your sources. See [DATABASE.md](DATABASE.md) for the schema, identity rules, transaction model and initialization command.

## Start with GHCR

These examples target Docker Engine on Linux with host networking for AirPlay. Publishing only HTTP through a bridge is insufficient for multicast discovery and receiver-initiated UDP timing/control traffic. Do not add `-p` / `ports` to the server in host mode.

```sh
docker pull ghcr.io/seancheung/harmonia-server:latest
docker run -d --name harmonia-server --restart unless-stopped \
  --network host \
  -v harmonia-data:/data \
  -v harmonia-cache:/cache \
  -v /absolute/path/to/music:/music:ro \
  -e HARMONIA_ORIGIN=http://localhost:8080 \
  ghcr.io/seancheung/harmonia-server:latest
```

For a source build, run `docker build -t harmonia-server .` and use `harmonia-server` instead of the GHCR image in the run command. Alternatively, set `MUSIC_PATH` in a local `.env` file and run `docker compose up -d --build`. The container includes FFmpeg/FFprobe. If you override the container user, grant it read access to music and write access to data/cache directories, plus permission to bind UDP 319/320 for AirPlay PTP.

The example allows the player at `http://localhost:8080`. Set `HARMONIA_ORIGIN` to the address where users open the player. The Compose example below routes browser requests through the player's Nginx proxy.

### Image tags and updates

The workflow publishes `ghcr.io/seancheung/harmonia-server` for Linux amd64 and arm64 after checks pass. Pushes to `main` update both `:main` and `:latest`; a stable release tag such as `v1.2.3` produces `:1.2.3` and also updates `:latest`. Prerelease tags do not update `:latest`. Use an existing version tag or digest for a pinned deployment. Images are available only after a successful publishing workflow.

To update, pull the chosen image and recreate the container with the same network mode, environment variables and volume mounts. Keep the `harmonia-data` volume to preserve library data.

Public GHCR packages require no login. For private packages, run `docker login ghcr.io -u YOUR_GITHUB_USERNAME` and authenticate with a personal access token (classic) with `read:packages` scope. The repository owner must configure package visibility for public pulls. See the [GHCR authentication documentation](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry).

Open the web player, visit **Settings**, add `/music` as a source, and choose **Update library**. Paths entered in the player are paths on the server, not paths on the browser's computer. Multiple sources belong to the same library. Original files are read-only inputs.

## Deploy both services with Docker Compose

Create a separate deployment directory containing the following `compose.yaml`. No source checkout or local image build is required.

```yaml
name: harmonia

services:
  server:
    image: ghcr.io/seancheung/harmonia-server:latest
    restart: unless-stopped
    network_mode: host
    environment:
      HARMONIA_AIRPLAY_TRACE: "${HARMONIA_AIRPLAY_TRACE:-false}"
      HARMONIA_AIRPLAY_ARTWORK: "${HARMONIA_AIRPLAY_ARTWORK:-false}"
      HARMONIA_DISABLE_AIRPLAY: "${HARMONIA_DISABLE_AIRPLAY:-false}"
      HARMONIA_LISTEN: "${HARMONIA_LISTEN:-:8090}"
      HARMONIA_ORIGIN: "${HARMONIA_ORIGIN:-http://${HARMONIA_HOST:-localhost}:8080}"
      HARMONIA_TOKEN: "${HARMONIA_TOKEN:-}"
    volumes:
      - data:/data
      - cache:/cache
      - type: bind
        source: ${MUSIC_PATH:?Set MUSIC_PATH in .env}
        target: /music
        read_only: true
        bind:
          create_host_path: false

  web-player:
    image: ghcr.io/seancheung/harmonia-web-player:latest
    restart: unless-stopped
    depends_on:
      server:
        condition: service_healthy
    extra_hosts:
      - "host.docker.internal:host-gateway"
    environment:
      API_UPSTREAM: "${API_UPSTREAM:-http://host.docker.internal:8090}"
    ports:
      - "8080:80"

volumes:
  data:
  cache:
```

Create a `.env` file beside it:

```dotenv
MUSIC_PATH=/absolute/path/to/music
HARMONIA_ORIGIN=http://localhost:8080
HARMONIA_LISTEN=:8090
API_UPSTREAM=http://host.docker.internal:8090
HARMONIA_TOKEN=
```

Use an existing absolute music directory readable by the container user. The named `data` volume holds persistent library metadata and playback settings; the separate `cache` volume holds artwork, transcoding and waveform caches.

For LAN access, set `HARMONIA_ORIGIN` to the player's origin, for example `http://192.168.1.20:8080`. If a gateway terminates HTTPS, use the public HTTPS origin.

Start both containers:

```sh
docker compose pull
docker compose up -d
docker compose ps
```

1. Open `http://localhost:8080` (or `http://192.168.1.20:8080` for the LAN example).
2. Leave **Settings → Server connection → Server URL** empty. If you set `HARMONIA_TOKEN`, enter that token and save.
3. Add `/music` as a source and run **Update library**.

Compose starts the player after the server's built-in `/api/health` check succeeds. The browser uses the player's origin for `/api/`. Nginx reaches the host-networked server through Docker's host gateway. Set `API_UPSTREAM` to the server origin reachable from the player container, with no path or trailing slash.

To update both services:

```sh
docker compose pull
docker compose up -d
```

To stop them, run `docker compose down`. Keep the deployment directory and project name unchanged so the same data volume is reused. Do not add `--volumes` unless you intend to delete the stored library data. Existing deployments with a different data volume must explicitly reuse that volume; this example does not migrate it.

AirPlay 1 / 2 audio is sent directly by Harmonia to one receiver on its LAN. Both the supplied Compose file and the examples above use Linux host networking. Allow mDNS discovery and receiver-initiated UDP timing/control traffic through the host firewall, including UDP 319/320 for PTP; those ports must be available. The web player can remain on a bridge network.

Docker Desktop host networking is an opt-in feature with different limitations from Docker Engine on Linux; see the [Docker host networking documentation](https://docs.docker.com/engine/network/drivers/host/). AirPlay discovery and playback on Docker Desktop require separate verification. For AirPlay on Windows/macOS, use the native server or a Linux host with direct LAN access. For browser-only playback, bridge networking with HTTP port publishing is an option, but does not provide the AirPlay connectivity described here.

## Native development

Requirements: Go 1.27 and a full FFmpeg build with `ffmpeg` and `ffprobe` on `PATH`. Some minimal FFmpeg distributions contain no encoders; `/api/capabilities` reports the actual output encoders available.

```sh
go mod download
go run ./cmd/harmonia
```

The default API is `http://localhost:8090/api`. SQLite and playback state live under `./data`; generated artwork, transcodes and waveforms live under `./cache/artwork`, `./cache/transcoding` and `./cache/waveforms`.

Run from the `harmonia-server` directory to automatically load its optional `.env` file at startup. Existing process environment variables take precedence, including explicitly empty values. The file supports literal `KEY=VALUE` entries, optional single/double quotes, comments, and an optional `export` prefix; shell expansion is not performed. Restart `go run ./cmd/harmonia` after editing it. Docker Compose users must run `docker compose up -d` to apply changed environment settings; `docker compose restart` retains the old container environment.

## Configuration

| Environment variable | Default | Purpose |
| --- | --- | --- |
| `HARMONIA_LISTEN` | `:8090` | HTTP listen address |
| `HARMONIA_AIRPLAY_TRACE` | `false` | Log AirPlay startup stage durations, first RTP packet and session reuse or reconnect reasons |
| `HARMONIA_AIRPLAY_ARTWORK` | `false` | Send AirPlay cover artwork when `true` or `1`; restart/recreate the server to apply |
| `HARMONIA_DISABLE_AIRPLAY` | `false` | Disable AirPlay discovery, pairing and remote playback (`true` or `1`); restart/recreate the server to apply |
| `HARMONIA_DATA` | `./data` (`/data` in Docker) | Persistent database, settings and AirPlay state |
| `HARMONIA_CACHE` | `./cache` (`/cache` in Docker) | Cache root containing `artwork`, `transcoding` and `waveforms` |
| `HARMONIA_FFMPEG` | `ffmpeg` | Full FFmpeg executable path |
| `HARMONIA_FFPROBE` | `ffprobe` | FFprobe executable path |
| `HARMONIA_ORIGIN` | `http://localhost:5173,http://127.0.0.1:5173` | Comma-separated permitted browser origins |
| `HARMONIA_TOKEN` | empty | Optional shared bearer token |

This service is intended for a private network. For exposure outside it, configure the shared token and terminate HTTPS at a reverse proxy. Enter the same token in the player's connection settings. Audio and artwork URLs accept a `token` query parameter for browser media elements; avoid logging query strings at a reverse proxy. There are no user accounts or permissions.

### Custom HTTP port and container health

For port 9090, set `HARMONIA_LISTEN=:9090` and `API_UPSTREAM=http://host.docker.internal:9090` in the Compose `.env` file, then run `docker compose up -d`. Host networking exposes the new port directly. With `docker run`, pass the listen setting to the server and the upstream setting to the player. The browser continues to use the player's origin.

The image health check reads `HARMONIA_LISTEN` at runtime and calls the unauthenticated `/api/health` endpoint. Empty/unset values default to `:8090`, matching the server. Wildcard listeners (`:9090`, `0.0.0.0:9090`, `[::]:9090`) are checked through loopback; explicit bind addresses are checked as configured. HTTP health does not verify AirPlay discovery or receiver connectivity.

## Library behavior

- Scanning is manual. Ordinary scans inspect file size and nanosecond modification time; full scans reread every allowed file and invalidate its conversion generation.
- Source-relative paths identify existing files. Tag edits preserve ID, date added, favorites, counts and playlist membership. Renames and moves create a new ID. Removed or excluded tracks become tombstones so ordinary playlists can display and clean missing entries.
- An unreadable source records an error without deleting its existing collection. A scan reports failures and never retries itself.
- Per-source keep/ignore globs use `/`, `*`, `**` and `?`. Ignore takes priority. Empty lines are discarded. Changing rules only takes effect at the next scan.
- FFprobe reads tags, stream format, duration, sample rate, bitrate and ReplayGain. Artists and genres split only on semicolons.
- Album identity normalizes album name, sorted album-artist members and year. Missing album artists fall back to track artists, then an unknown artist. Missing years remain distinct.
- Track artwork is resolved at scan time: check `cover`, `folder`, `front` (JPG, JPEG, PNG) in the track directory. If its name matches `(?i)^cd\s*\d+$`, check only its parent instead, ignoring images inside the disc directory. If no valid directory image exists, use that track's embedded image. Albums use only their first available track in disc/track/ID order (unknown numbers last); they never fall through to later tracks. Artists use the first album with artwork in stable album-ID order.
- Artwork resources and source fingerprints, including negative embedded-image results, are persisted in SQLite. Track and collection responses include `artwork: {url, revision}` or `null`. Images are immutable, content-addressed files in `${HARMONIA_CACHE}/artwork` (`/cache/artwork` in Docker). Successful scans remove unreferenced rows and files; failed, cancelled or inaccessible-source scans do not clean artwork. Original music-directory images are never deleted.
- Schema version 3 requires a fresh database; version 2 is rejected without migration. Existing databases are never automatically deleted.
- Local `.lrc` or `.txt` sidecars take priority over embedded lyric text. No artwork or lyrics are downloaded.

## Filtering, playlists and history

`GET /api/browse` validates nested `all`/`any` groups, up to 30 total nodes and four group levels. Folder rules match a source ID plus a full directory path and an optional recursive flag. Search covers music metadata and filenames, excluding server file paths. Sorting is stable, with missing values always last. Pagination happens after filtering and sorting; playback selections use `/api/queue/query` with a 500-track automatic loading limit.

Ordinary playlists store ordered IDs. An addition containing any duplicate fails atomically. The `move` action uses a one-based position in the complete list. Smart playlists store the same rule tree plus a sort field and direction, and evaluate against current metadata, favorites and counts.

Playback reports use an idempotency session ID. A session counts at 15 seconds of actual listening, or after an unseeked complete track shorter than 15 seconds. The browser measures played time rather than submitted playhead position. Recently played retains 500 distinct tracks; clearing it does not reset counts. This is a trusted single-user accounting API, not a fraud-resistant analytics service.

## Conversion and caching

Set `HARMONIA_CACHE` to choose the common cache root, independently of `HARMONIA_DATA`. Docker defaults to `/cache`, with `/cache/artwork`, `/cache/transcoding` and `/cache/waveforms`; mount a separate writable cache volume there. Transcode limits and clearing apply only to `transcoding`. SQLite, settings and AirPlay state remain under `HARMONIA_DATA`. Restart after changing the root. Old cache directories are neither read nor migrated; rescan the library to rebuild artwork, while transcodes and waveforms regenerate on demand.

Rule sets are ordered. Every configured condition must match; the first matching rule selects output codec, bitrate in kbps and sample rate in Hz. No selection or no match serves the original file directly with HTTP range support. Capabilities come from installed FFmpeg encoders. A conversion failure is reported, not silently retried using another codec.

The persistent cache defaults to 5 GiB and evicts least-recently-used inactive entries. A key includes the track generation, file signature and actual output settings, not the rule-set name. Browser transcodes never contain ReplayGain. Native AirPlay playback and HTTP AirPlay previews share normalized WAV entries keyed by effective gain and channel count. Equivalent gain settings reuse the same samples. In-progress files are never considered complete cache entries. Active files survive manual cleanup and are removed on release. When a result does not fit the cache, it is served from a temporary file and removed after the request; conversion currently finishes before that file is served, so long files can have an initial preparation delay.

## Native AirPlay 1 / 2 (single receiver)

AirPlay cover artwork is disabled by default; no image or image/none requests are sent. Title, artist, album and playback progress are still sent. To opt in, set `HARMONIA_AIRPLAY_ARTWORK=true` in `.env` (native/Compose), or pass `-e HARMONIA_AIRPLAY_ARTWORK=true` to `docker run`, then restart the server or recreate the container. Empty/unset or invalid values use `false`. When enabled, a cover transport failure before audio starts triggers one reconnect without artwork for that attempt.

AirPlay shuffle plays each distinct queued track once per round. List repeat starts another shuffled round only after that round completes, avoiding the same track across the boundary when alternatives exist. The server owns this order for automatic transitions and the player's shuffle Next button. Round progress is saved with the remote queue; starting a replacement queue or toggling shuffle resets it. Explicitly selecting a track or going back can replay a track intentionally.

To disable AirPlay (for example, when OwnTone already uses UDP 319/320), set `HARMONIA_DISABLE_AIRPLAY=true` in `.env` for native/Compose deployments, or pass `-e HARMONIA_DISABLE_AIRPLAY=true` to `docker run`. Restart the native server or recreate the container. Browser playback and library APIs remain available. AirPlay is not initialized and opens no discovery or timing sockets; existing pairing and remote queue files are preserved. Set it back to `false` and restart to re-enable. Boolean values follow Go's `strconv.ParseBool` (`true`/`false`, `1`/`0`, and supported case variants); empty/unset values default to `false`, and invalid values log a warning and use `false`.

Harmonia owns the remote queue, playback clock and FFmpeg decoder and sends audio directly over a native AirPlay 1 (RAOP) or AirPlay 2 session. No external AirPlay daemon or AirPlay library is used. The Go implementation lives in `internal/airplay`; `golang.org/x/crypto` supplies cryptographic primitives only. AirPlay 2 is preferred when both services are advertised. Multiroom is not supported.

1. Run Harmonia on the receiver's IPv4 LAN and open **Playback devices** in the web player.
2. Select one discovered AirPlay output. Discovery uses the service's advertised port and capabilities, not model-name rules.
3. For protected outputs, click **Pair** to initiate pairing, then enter the PIN. Credentials and the sender identity are stored in `airplay-identity.json` with mode 0600.
4. Start a track. `loading` covers connection, authentication and initial buffering; `play` describes the sender's scheduled audible timeline, not receiver-confirmed sound.

AirPlay 1 supports plaintext or RSA/AES encrypted RAOP over UDP; password/PIN and FairPlay-only legacy receivers are not yet supported. AirPlay 2 retains HAP authentication and encrypted transport. The current transport is realtime ALAC, stereo 44.1 kHz/16-bit, with verbatim ALAC frames. AirPlay ReplayGain is configured separately in Web/iOS settings and persisted on the server, shared by all clients. Playback requests cannot override it. FFmpeg decodes source files and applies ReplayGain once into the shared WAV cache. Native playback reads the cached PCM directly without running FFmpeg on a hit; pause/resume, seek and reconnect reuse the same whole-track entry. On a miss, receiver setup and decoding run concurrently. Playback can read the private WAV after the first 100 ms of PCM is available (or at EOF for shorter tracks). A successful conversion publishes the same whole-track cache entry. Sequential playback prefetches the next track (including list-repeat wraparound); shuffle does not speculate on its next random selection; client conversion rules do not control the transport format. Queue changes happen locally without URL submission or a second media server. Pause retains a successfully flushed session for up to 30 seconds. Resume, replay and manual track changes on the same output can reuse the connection. An unsupported flush or expired connection falls back to a new session. Closing a page does not stop the server. Queue/output/position persist, but a server restart restores paused state and requires discovery before reconnecting. An event-channel EOF before any audio packets are sent triggers one fresh-session retry after a short delay. Failures after audio starts, or a failed retry, stop playback with an explicit error; further retries are user-initiated.

The sender implements transient HAP and persistent PIN pairing, encrypted RTSP/event channels, RTP audio/retransmission, NTP timing and a unicast PTP sender clock selected from advertised capabilities. For PTP, UDP 319/320 must be available and bindable by the server (Linux deployments may require `CAP_NET_BIND_SERVICE`). The receiver must be able to reach the server's negotiated UDP timing/control ports. Merely exposing HTTP port 8090 through a Docker bridge is insufficient. IPv6-only receivers, peer-to-peer/AWDL discovery, buffered type-103 audio, receiver-clock following and MediaRemote now-playing UI are outside this first implementation.

This is an experimental native sender. Automated tests exercise an in-process receiver over real loopback TCP/UDP, including pairing, authenticated control/audio, event acknowledgement and retransmission. They do not establish interoperability with physical receivers or their firmware. Hardware playback and PTP interoperability still require acceptance testing. Refer to `AIRPLAY.md` for implementation boundaries and the test procedure.

## API overview

See [API.md](API.md) for request bodies and examples. JSON errors use `{ "error": "message" }` and unsuccessful HTTP status codes. Mutations commit before returning success. `GET /api/health` is unauthenticated; all other routes honor `HARMONIA_TOKEN` when set.

## Persistence and implementation

The SQLite WAL database stores normalized relational data and commits mutations atomically. Page APIs read immutable in-memory state, filter and group on the server, and return bounded pages. Clients no longer bootstrap full-library snapshots. Uncached grouping still scans library metadata; benchmark unusually large collections. Serialized page responses are cached by library revision with a 120-entry, 20 MB limit.

Music sources are never modified. Only application-owned files under the data and cache directories are written or cleaned. There is no background filesystem watcher, online metadata service, offline playback cache, backup workflow or multi-user model.

## Validation and CI

```sh
go test ./...
go vet ./...
docker build --target test -t harmonia-server:test .
```

The Docker test stage runs `go test -race -cover ./...` and `go vet ./...` with full FFmpeg support. Native integration tests skip when that support is absent. Tests cover grouped filters, sort boundaries, album identity, path globs, atomic playlist edits, missing entries, history, scanner identity, artwork refresh, cache leases and native AirPlay queue/timer commands.

GitHub Actions tests pull requests. Pushes to `main` and `v*` tags additionally build and publish linux/amd64 and linux/arm64 images to `ghcr.io/seancheung/harmonia-server`. Copy this directory as the repository root; no root-level workspace configuration is needed.

Folder views can sort files and directories by filename, filesystem modification time, or filesystem creation time. Run an incremental scan after upgrading to populate timestamps. Windows uses CreationTime; Linux uses statx birth time when supported by the filesystem. Unsupported creation times remain unknown and sort last in either direction; inode change time and library added time are not substituted.


### Native multi-value tags

The server preserves repeated Vorbis Comment fields in native FLAC and Ogg Vorbis/Opus files, and null-separated ID3v2.4 text values in MP3 files. Values are exposed and stored as arrays in the single `tags` map, including single-value tags; artist/album/genre display columns remain available for grouping and search. Artist, album artist and genre values are split first at native boundaries, then at semicolons and any extra characters configured in server settings. A slash inside a native value is preserved unless `/` is configured.

The next ordinary library scan rereads metadata created by older versions once, preserving track IDs, favorites and play counts. Music files are not modified. Other tag formats continue to use ffprobe metadata; encrypted ID3 text frames or malformed native metadata produce a scan error and retain the previous library entry. Native metadata reads are bounded to 64 MiB.

### Waveform cache

`GET /api/tracks/{id}/waveform` generates 512 amplitude peaks on demand using FFmpeg. Results are cached under `HARMONIA_CACHE/waveforms`, with one replaceable JSON file per track. Changes to the track revision or source file invalidate its cached waveform. Generation is serialized, streams decoded samples without retaining the full audio, and has a 90-second timeout. These small files are separate from the transcoding cache limit. No waveforms are generated during library scans.

### Playlist list API

`GET /api/playlists?type=all|normal|smart` returns `{ "playlists": [...] }` without music-library tracks. Omitted or empty `type` means `all`; unknown values return HTTP 400. An empty result is `[]`. Playlist summaries retain smart rules but omit ordered track IDs. Existing authentication applies.

### Page APIs

Current Web and iOS clients load `/api/config`, `/api/home` and paginated `/api/browse` responses with ETag revalidation. `/api/library/version` detects changes without downloading tracks. `/api/queue/query` caps Play all at 500 tracks on the server. Playlist summaries omit membership IDs. See [API.md](API.md#page-based-clients) for query fields, limits and cache behavior. The old full-library, incremental-sync, track-query and membership endpoints have been removed. Upgrade both clients together with this server.

AirPlay keeps its own persistent repeat and shuffle modes; selecting server output reads them without copying local modes, and returning to local restores local modes. Server settings include a separate playback failure policy (Stop by default, or Skip for source/decode failures). Skip stops after all candidates fail; receiver/transport errors always stop. Clients no longer send conversion rules in AirPlay playback commands.
