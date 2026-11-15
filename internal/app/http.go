package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Listen, DataDir, CacheDir, FFprobe, FFmpeg, Origin, Token string
	DisableAirPlay                                            bool
	AirPlayArtwork                                            bool
}

func env(k, v string) string {
	if s := os.Getenv(k); s != "" {
		return s
	}
	return v
}
func ConfigFromEnv() Config {
	disabled, err := strconv.ParseBool(env("HARMONIA_DISABLE_AIRPLAY", "false"))
	if err != nil {
		log.Printf("Invalid HARMONIA_DISABLE_AIRPLAY value; using false")
	}
	artwork, err := strconv.ParseBool(env("HARMONIA_AIRPLAY_ARTWORK", "false"))
	if err != nil {
		log.Printf("Invalid HARMONIA_AIRPLAY_ARTWORK value; using false")
	}
	return Config{AirPlayArtwork: artwork, Listen: env("HARMONIA_LISTEN", ":8090"), DataDir: env("HARMONIA_DATA", "./data"), CacheDir: env("HARMONIA_CACHE", "./cache"), FFprobe: env("HARMONIA_FFPROBE", "ffprobe"), FFmpeg: env("HARMONIA_FFMPEG", "ffmpeg"), Origin: env("HARMONIA_ORIGIN", "http://localhost:5173,http://127.0.0.1:5173"), Token: os.Getenv("HARMONIA_TOKEN"), DisableAirPlay: disabled}
}

type App struct {
	playbackMu       sync.Mutex
	playbackSettings PlaybackSettings
	pages            pageCache
	config           Config
	store            *Store
	scanner          *Scanner
	cache            *Cache
	remote           *Remote
	waveformSlot     chan struct{}
}

func New(c Config) (*App, error) {
	if c.CacheDir == "" {
		c.CacheDir = "./cache"
	}
	for _, name := range []string{"artwork", "transcoding", "waveforms"} {
		if err := os.MkdirAll(filepath.Join(c.CacheDir, name), 0755); err != nil {
			return nil, fmt.Errorf("create %s cache directory: %w", name, err)
		}
	}
	s, e := OpenStore(filepath.Join(c.DataDir, "harmonia.sqlite"))
	if e != nil {
		return nil, e
	}
	art := filepath.Join(c.CacheDir, "artwork")
	a := &App{config: c, store: s, waveformSlot: make(chan struct{}, 1)}
	if e = a.loadPlaybackSettings(); e != nil {
		s.Close()
		return nil, e
	}
	a.scanner = &Scanner{store: s, ffprobe: c.FFprobe, ffmpeg: c.FFmpeg, artDir: art}
	a.scanner.cleanWaveforms = a.cleanWaveforms
	a.cache = NewCache(filepath.Join(c.CacheDir, "transcoding"), c.FFmpeg, s)
	if !c.DisableAirPlay {
		a.remote, e = NewRemote(a)
		if e != nil {
			_ = s.Close()
			return nil, e
		}
	}
	return a, nil
}
func (a *App) Close() {
	a.scanner.mu.Lock()
	if a.scanner.cancel != nil {
		a.scanner.cancel()
	}
	a.scanner.mu.Unlock()
	a.scanner.wg.Wait()
	if a.remote != nil {
		a.remote.Close()
	}
	_ = a.store.Close()
}
func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func problem(w http.ResponseWriter, e error) { respond(w, 400, map[string]string{"error": e.Error()}) }
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 2*1024*1024)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		problem(w, e)
		return false
	}
	return true
}
func (a *App) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, map[string]any{"status": "ok", "version": "1.0.0"})
	})
	m.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		a.servePage(w, r, func(state State) any {
			st := state
			st.Sources = append([]Source{}, st.Sources...)
			for i := range st.Sources {
				st.Sources[i].FolderTimes = nil
			}
			return map[string]any{"sources": st.Sources, "ruleSets": st.RuleSets, "cacheLimit": st.CacheLimit, "tagSeparators": st.TagSeparators}
		})
	})
	m.HandleFunc("GET /api/library/version", func(w http.ResponseWriter, r *http.Request) {
		a.store.mu.RLock()
		cursor := a.store.pageVersion()
		a.store.mu.RUnlock()
		pageJSON(w, r, map[string]string{"version": cursor})
	})
	m.HandleFunc("GET /api/home", a.home)
	m.HandleFunc("GET /api/browse", a.browse)
	m.HandleFunc("GET /api/queue/query", a.browseQueue)
	m.HandleFunc("POST /api/tracks/resolve", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IDs []string `json:"ids"`
		}
		if !decode(w, r, &body) {
			return
		}
		if len(body.IDs) > 200 {
			respond(w, 400, map[string]string{"error": "at most 200 IDs are allowed"})
			return
		}
		tracks := a.store.Tracks(body.IDs)
		separators := a.store.snapshot().TagSeparators
		for i := range tracks {
			tracks[i] = cleanTrack(tracks[i], separators)
		}
		respond(w, 200, map[string]any{"items": tracks})
	})
	m.HandleFunc("POST /api/sources", a.sources)
	m.HandleFunc("PUT /api/sources/{id}", a.sources)
	m.HandleFunc("DELETE /api/sources/{id}", a.sources)
	m.HandleFunc("GET /api/scan", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, a.scanner.Status()) })
	m.HandleFunc("DELETE /api/scan", func(w http.ResponseWriter, r *http.Request) {
		a.scanner.Stop()
		respond(w, 202, a.scanner.Status())
	})
	m.HandleFunc("POST /api/scan", func(w http.ResponseWriter, r *http.Request) {
		if !a.scanner.Start(r.URL.Query().Get("force") == "true") {
			respond(w, 409, map[string]string{"error": "scan already running"})
			return
		}
		respond(w, 202, a.scanner.Status())
	})
	m.HandleFunc("PUT /api/tracks/{id}/favorite", a.favorite)
	m.HandleFunc("POST /api/tracks/{id}/played", a.played)
	m.HandleFunc("DELETE /api/recent", a.clearRecent)
	m.HandleFunc("GET /api/playlists", func(w http.ResponseWriter, r *http.Request) {
		kind := r.URL.Query().Get("type")
		if kind == "" {
			kind = "all"
		}
		if kind != "all" && kind != "normal" && kind != "smart" {
			respond(w, 400, map[string]string{"error": "type must be all, normal or smart"})
			return
		}
		playlists := a.store.PlaylistSummaries(kind)
		pageJSON(w, r, map[string]any{"playlists": playlists})
	})
	m.HandleFunc("POST /api/playlists", a.playlists)
	m.HandleFunc("PUT /api/playlists/{id}", a.playlists)
	m.HandleFunc("DELETE /api/playlists/{id}", a.playlists)
	m.HandleFunc("POST /api/playlists/{id}/items", a.playlistItems)
	m.HandleFunc("GET /api/tracks/{id}/stream", a.stream)
	m.HandleFunc("GET /api/tracks/{id}/audio-info", a.audioInfo)
	m.HandleFunc("GET /api/artwork/{revision}", a.artwork)
	m.HandleFunc("GET /api/albums/{id}/cover", a.albumCover)
	m.HandleFunc("GET /api/tracks/{id}/cover", a.cover)
	m.HandleFunc("GET /api/tracks/{id}/waveform", a.waveform)
	m.HandleFunc("GET /api/tracks/{id}/lyrics", a.lyrics)
	m.HandleFunc("GET /api/cache", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, a.cache.Status()) })
	m.HandleFunc("DELETE /api/cache", func(w http.ResponseWriter, r *http.Request) { a.cache.Clear(); respond(w, 200, a.cache.Status()) })
	m.HandleFunc("PUT /api/cache", a.cacheSettings)
	m.HandleFunc("PUT /api/tag-settings", a.tagSettings)
	m.HandleFunc("GET /api/playback-settings", a.getPlaybackSettings)
	m.HandleFunc("PUT /api/playback-settings", a.putPlaybackSettings)
	m.HandleFunc("POST /api/rule-sets", a.ruleSets)
	m.HandleFunc("PUT /api/rule-sets/{id}", a.ruleSets)
	m.HandleFunc("DELETE /api/rule-sets/{id}", a.ruleSets)
	m.HandleFunc("GET /api/capabilities", a.capabilities)
	if a.remote != nil {
		m.HandleFunc("GET /api/outputs", a.remote.Outputs)
		m.HandleFunc("GET /api/remote", a.remote.Status)
		m.HandleFunc("POST /api/remote", a.remote.Command)
	} else {
		m.HandleFunc("GET /api/outputs", func(w http.ResponseWriter, r *http.Request) {
			respond(w, 200, map[string]any{"outputs": []any{}, "protocols": []string{}, "maxSelected": 0})
		})
		m.HandleFunc("GET /api/remote", func(w http.ResponseWriter, r *http.Request) {
			respond(w, 200, map[string]any{"configured": false, "player": map[string]any{"state": "stop"}, "queue": []any{}})
		})
		m.HandleFunc("POST /api/remote", func(w http.ResponseWriter, r *http.Request) {
			respond(w, http.StatusServiceUnavailable, map[string]string{"error": "AirPlay is disabled by HARMONIA_DISABLE_AIRPLAY"})
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				log.Printf("request panic: %v", v)
				respond(w, 500, map[string]string{"error": "internal server error"})
			}
		}()
		origin := r.Header.Get("Origin")
		if origin != "" {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			// Same-origin media requests may include Origin, including through
			// a development proxy that preserves the browser-facing Host.
			valid := origin == scheme+"://"+r.Host
			for _, o := range strings.Split(a.config.Origin, ",") {
				if origin == strings.TrimSpace(o) {
					valid = true
				}
			}
			if !valid {
				respond(w, 403, map[string]string{"error": "origin not allowed"})
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Range, If-None-Match")
			w.Header().Set("Access-Control-Expose-Headers", "Accept-Ranges, Content-Range, Content-Length, ETag")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		}
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" {
			token = r.URL.Query().Get("token")
		}
		if a.config.Token != "" && token != a.config.Token && r.URL.Path != "/api/health" {
			respond(w, 401, map[string]string{"error": "authentication required"})
			return
		}
		m.ServeHTTP(w, r)
	})
}
func (a *App) sources(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var src Source
	if r.Method != "DELETE" {
		if !decode(w, r, &src) {
			return
		}
		src.Name = strings.TrimSpace(src.Name)
		p, e := filepath.Abs(src.Path)
		if e != nil || src.Name == "" || !filepath.IsAbs(src.Path) {
			problem(w, errors.New("name and absolute server path required"))
			return
		}
		src.Path = filepath.Clean(p)
		src.Keep = cleanRules(src.Keep)
		src.Ignore = cleanRules(src.Ignore)
		for _, rules := range [][]string{src.Keep, src.Ignore} {
			for _, rule := range rules {
				if strings.Contains(rule, "..") || strings.HasPrefix(rule, "/") || strings.Contains(rule, ":") {
					problem(w, errors.New("rules must be relative paths"))
					return
				}
			}
		}
	}
	update := a.store.UpdateMetadata
	if r.Method == "DELETE" {
		update = a.store.Update
	}
	e := update(func(st *State) error {
		if r.Method != "DELETE" {
			for _, existing := range st.Sources {
				if existing.ID != id && strings.EqualFold(strings.TrimSpace(existing.Name), src.Name) {
					return errors.New("sourceNameExists")
				}
			}
		}
		if r.Method == "POST" {
			for _, s := range st.Sources {
				if s.Path == src.Path {
					return errors.New("source already exists")
				}
			}
			src.ID = newID()
			st.Sources = append(st.Sources, src)
			return nil
		}
		for i, s := range st.Sources {
			if s.ID == id {
				if r.Method == "DELETE" {
					st.Sources = append(st.Sources[:i], st.Sources[i+1:]...)
					for j := range st.Tracks {
						if st.Tracks[j].SourceID == id {
							st.Tracks[j].Missing = true
							st.Tracks[j].Favorite = false
						}
					}
				} else {
					if src.Path != s.Path {
						return errors.New("remove and add a new source to change its root path")
					}
					src.ID = id
					src.Error = s.Error
					st.Sources[i] = src
				}
				return nil
			}
		}
		return errors.New("source not found")
	})
	if e != nil {
		problem(w, e)
		return
	}
	respond(w, 200, src)
}
func (a *App) favorite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Favorite bool `json:"favorite"`
	}
	if !decode(w, r, &body) {
		return
	}
	e := a.store.SetFavorite(r.PathValue("id"), body.Favorite)
	if e != nil {
		problem(w, e)
		return
	}
	respond(w, 200, body)
}
func (a *App) played(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Session   string  `json:"session"`
		Seconds   float64 `json:"seconds"`
		Completed bool    `json:"completed"`
		Seeked    bool    `json:"seeked"`
	}
	if !decode(w, r, &b) {
		return
	}
	if len(b.Session) < 16 || len(b.Session) > 100 || b.Seconds < 0 {
		problem(w, errors.New("invalid playback session"))
		return
	}
	e := a.store.RecordPlayed(r.PathValue("id"), b.Session, b.Seconds, b.Completed, b.Seeked, time.Now())
	if e != nil {
		problem(w, e)
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}
func trimRecent(st *State) {
	ts := append([]Track{}, st.Tracks...)
	sortTracks(ts, "lastPlayed", true)
	if len(ts) > 500 {
		remove := map[string]bool{}
		for _, t := range ts[500:] {
			remove[t.ID] = true
		}
		for i := range st.Tracks {
			if remove[st.Tracks[i].ID] {
				st.Tracks[i].LastPlayed = 0
			}
		}
	}
}
func (a *App) clearRecent(w http.ResponseWriter, r *http.Request) {
	e := a.store.ClearRecent()
	if e != nil {
		problem(w, e)
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}
func (a *App) playlists(w http.ResponseWriter, r *http.Request) {
	var p Playlist
	if r.Method != "DELETE" {
		if !decode(w, r, &p) {
			return
		}
		p.Name = strings.TrimSpace(p.Name)
		if p.Name == "" {
			problem(w, errors.New("playlist name required"))
			return
		}
		if p.Smart {
			if p.Rule == nil {
				problem(w, errors.New("smart playlist needs rules"))
				return
			}
			if e := p.Rule.Validate(); e != nil {
				problem(w, e)
				return
			}
			if p.Sort == "" {
				p.Sort = "addedAt"
				p.Desc = true
			}
		}
	}
	e := a.store.UpdateMetadata(func(st *State) error {
		if r.Method == "POST" {
			p.ID = newID()
			p.Tracks = []string{}
			st.Playlists = append(st.Playlists, p)
			return nil
		}
		for i, old := range st.Playlists {
			if old.ID == r.PathValue("id") {
				if r.Method == "DELETE" {
					st.Playlists = append(st.Playlists[:i], st.Playlists[i+1:]...)
				} else {
					p.ID = old.ID
					p.Tracks = old.Tracks
					if old.Smart != p.Smart {
						return errors.New("playlist type cannot change")
					}
					st.Playlists[i] = p
				}
				return nil
			}
		}
		return errors.New("playlist not found")
	})
	if e != nil {
		problem(w, e)
		return
	}
	p.Tracks = []string{}
	respond(w, 200, p)
}
func (a *App) playlistItems(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Action   string   `json:"action"`
		IDs      []string `json:"ids"`
		Position int      `json:"position"`
	}
	if !decode(w, r, &b) {
		return
	}
	e := a.store.UpdateMetadata(func(st *State) error {
		for i := range st.Playlists {
			p := &st.Playlists[i]
			if p.ID != r.PathValue("id") {
				continue
			}
			if p.Smart {
				return errors.New("smart playlists cannot be manually edited")
			}
			tracks := map[string]Track{}
			for _, t := range st.Tracks {
				tracks[t.ID] = t
			}
			switch b.Action {
			case "add":
				seen := map[string]bool{}
				for _, id := range p.Tracks {
					seen[id] = true
				}
				for _, id := range b.IDs {
					if seen[id] {
						return fmt.Errorf("duplicate track: %s", id)
					}
					t, ok := tracks[id]
					if !ok || t.Missing {
						return fmt.Errorf("track unavailable: %s", id)
					}
					seen[id] = true
				}
				p.Tracks = append(p.Tracks, b.IDs...)
			case "remove", "clean":
				out := []string{}
				for _, id := range p.Tracks {
					remove := false
					if b.Action == "clean" {
						t, ok := tracks[id]
						remove = !ok || t.Missing
					} else {
						for _, v := range b.IDs {
							if id == v {
								remove = true
							}
						}
					}
					if !remove {
						out = append(out, id)
					}
				}
				p.Tracks = out
			case "move":
				if len(b.IDs) != 1 || b.Position < 1 || b.Position > len(p.Tracks) {
					return errors.New("invalid full-list position")
				}
				from := -1
				for j, id := range p.Tracks {
					if id == b.IDs[0] {
						from = j
					}
				}
				if from < 0 {
					return errors.New("item not found")
				}
				id := p.Tracks[from]
				p.Tracks = append(p.Tracks[:from], p.Tracks[from+1:]...)
				pos := b.Position - 1
				p.Tracks = append(p.Tracks, "")
				copy(p.Tracks[pos+1:], p.Tracks[pos:])
				p.Tracks[pos] = id
			default:
				return errors.New("unknown action")
			}
			return nil
		}
		return errors.New("playlist not found")
	})
	if e != nil {
		problem(w, e)
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}
func (a *App) track(id string) (Track, string, error) {
	return trackFromState(a.store.TrackState(id), id)
}

func trackFromState(st State, id string) (Track, string, error) {
	for _, t := range st.Tracks {
		if t.ID == id && !t.Missing {
			for _, s := range st.Sources {
				if s.ID == t.SourceID {
					p := filepath.Join(s.Path, filepath.FromSlash(t.Path))
					resolved, e := filepath.EvalSymlinks(p)
					if e != nil {
						return t, "", e
					}
					root, e := filepath.EvalSymlinks(s.Path)
					if e != nil {
						return t, "", e
					}
					rel, e := filepath.Rel(root, resolved)
					if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
						return t, "", errors.New("file outside source")
					}
					return t, resolved, nil
				}
			}
		}
	}
	return Track{}, "", errors.New("track unavailable")
}
func (a *App) albumCover(w http.ResponseWriter, r *http.Request) {
	var first *Track
	for _, t := range a.store.snapshot().Tracks {
		if t.AlbumID == r.PathValue("id") && !t.Missing && (first == nil || artworkTrackLess(t, *first)) {
			track := t
			first = &track
		}
	}
	if first == nil {
		http.NotFound(w, r)
		return
	}
	coverInfo(w, r, *first)
}

func (a *App) cover(w http.ResponseWriter, r *http.Request) {
	st := a.store.TrackState(r.PathValue("id"))
	if len(st.Tracks) == 0 || st.Tracks[0].Missing {
		http.NotFound(w, r)
		return
	}
	coverInfo(w, r, st.Tracks[0])
}

func coverInfo(w http.ResponseWriter, r *http.Request, t Track) {
	art := trackArtwork(t)
	if art == nil {
		http.NotFound(w, r)
		return
	}
	pageJSON(w, r, art)
}

func (a *App) artwork(w http.ResponseWriter, r *http.Request) {
	revision := r.PathValue("revision")
	var mime string
	if err := a.store.queryDB.QueryRow("SELECT mime FROM artworks WHERE id=?", revision).Scan(&mime); err != nil {
		http.NotFound(w, r)
		return
	}
	path := a.cachedArtworkPath(revision)
	file, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("ETag", fmt.Sprintf("%q", revision))
	w.Header().Set("Content-Type", mime)
	http.ServeContent(w, r, "artwork", time.Time{}, file)
}
func (a *App) lyrics(w http.ResponseWriter, r *http.Request) {
	t, _, e := a.track(r.PathValue("id"))
	if e != nil {
		problem(w, e)
		return
	}
	lyrics := t.Lyrics
	if strings.TrimSpace(lyrics) == "" {
		lyrics = embeddedLyrics(tagStrings(t.Tags))
	}
	respond(w, 200, map[string]string{"lyrics": lyrics})
}
func (a *App) cacheSettings(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Limit int64 `json:"limit"`
	}
	if !decode(w, r, &b) {
		return
	}
	if b.Limit < 0 {
		problem(w, errors.New("cache limit must be nonnegative"))
		return
	}
	if e := a.store.UpdateMetadata(func(st *State) error { st.CacheLimit = b.Limit; return nil }); e != nil {
		problem(w, e)
		return
	}
	a.cache.Trim()
	respond(w, 200, a.cache.Status())
}
func intQuery(r *http.Request, key string) int {
	v, _ := strconv.Atoi(r.URL.Query().Get(key))
	return v
}

func cleanRules(rules []string) []string {
	out := []string{}
	for _, r := range rules {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, r)
		}
	}
	return out
}
