package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/harmonia/harmonia-server/internal/airplay"
)

type remoteSession interface {
	Stream(context.Context, io.Reader, func(time.Duration)) error
	Volume(int) error
	Metadata(airplay.TrackMetadata) error
	Artwork([]byte) error
	Close()
}

type resumableSession interface {
	remoteSession
	Flush() error
	Resume() error
}
type RemoteSaved struct {
	PlaybackSession string   `json:"playbackSession,omitempty"`
	Listened        float64  `json:"listened,omitempty"`
	Counted         bool     `json:"counted,omitempty"`
	Seeked          bool     `json:"seeked,omitempty"`
	Queue           []string `json:"queue"`
	Index           int      `json:"index"`
	Position        int      `json:"position"`
	Output          string   `json:"output"`
	Volume          int      `json:"volume"`
	Gain            string   `json:"gain"`
	GainContext     string   `json:"gainContext"`
	Preamp          float64  `json:"preamp"`
	Protect         bool     `json:"protect"`
	Failure         string   `json:"failure"`
	Repeat          string   `json:"repeat"`
	Shuffle         bool     `json:"shuffle"`
	ShuffleVisited  []string `json:"shuffleVisited,omitempty"`
	Deadline        int64    `json:"deadline"`
	Finish          bool     `json:"finish"`
	Waiting         bool     `json:"waiting"`
}
type remoteIdentity struct {
	ID          string                         `json:"id"`
	Credentials map[string]airplay.Credentials `json:"credentials"`
}

// Only track/source failures are skippable; receiver and transport failures stop.
type remoteTrackError struct{ error }

type remoteEnd struct {
	generation uint64
	err        error
}
type Remote struct {
	heldRelease                sync.Mutex // serialize teardown before a new connection binds clock ports
	playback                   sync.Mutex
	commands                   sync.Mutex
	mu                         sync.Mutex
	volumeKnown, volumePending bool
	readVolume                 func(context.Context, airplay.Device, string, *airplay.Credentials) (int, error)
	app                        *App
	failed                     map[string]bool
	saved                      RemoteSaved
	identity                   remoteIdentity
	state, lastError           string
	pairingRequired            map[string]bool
	devices                    map[string]airplay.Device
	stopDiscovery              context.CancelFunc
	discoveryDone              chan struct{}
	connect                    func(context.Context, airplay.Device, string, *airplay.Credentials) (remoteSession, error)
	openPCM                    func(context.Context, Track, string, RemoteSaved) (io.Reader, func(), error)
	cancel                     context.CancelFunc
	session                    remoteSession
	workerDone                 chan struct{}
	generation                 uint64
	end                        chan remoteEnd
	done                       chan struct{}
	wg                         sync.WaitGroup
	pair                       *airplay.Pairing
	pairID                     string
	pairExpiry                 *time.Timer
	closed                     bool

	// Protected by mu. A worker claims the flushed session only after its PCM is ready.
	trace     *airplay.PlaybackTrace
	held      resumableSession
	holdUntil time.Time
}

func NewRemote(a *App) (*Remote, error) {
	r := &Remote{app: a, state: "stop", devices: map[string]airplay.Device{}, end: make(chan remoteEnd, 16), done: make(chan struct{}), saved: RemoteSaved{Volume: 50, Failure: "stop", Repeat: "off", Gain: "off", GainContext: "track", Protect: true}}
	r.pairingRequired = map[string]bool{}
	r.readVolume = airplay.ReadVolume
	r.openPCM = a.remotePCM
	r.connect = func(ctx context.Context, d airplay.Device, id string, c *airplay.Credentials) (remoteSession, error) {
		return airplay.Connect(ctx, d, id, c)
	}
	if b, e := os.ReadFile(filepath.Join(a.config.DataDir, "remote.json")); e == nil {
		if e = json.Unmarshal(b, &r.saved); e != nil {
			return nil, fmt.Errorf("read remote queue: %w", e)
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return nil, fmt.Errorf("read remote queue: %w", e)
	}
	settings := a.currentPlaybackSettings()
	r.saved.Gain, r.saved.Preamp, r.saved.Protect, r.saved.Failure = settings.Gain, settings.Preamp, settings.Protect, settings.Failure
	r.saved.Index = max(0, min(r.saved.Index, max(0, len(r.saved.Queue)-1)))
	r.markShuffleLocked()
	r.saved.Position = max(0, r.saved.Position)
	r.saved.Volume = max(0, min(100, r.saved.Volume))
	r.saved.Waiting = false
	r.saved.Deadline = 0
	r.saved.Finish = false
	if len(r.saved.Queue) > 0 {
		r.state = "pause"
	}
	p := filepath.Join(a.config.DataDir, "airplay-identity.json")
	if b, e := os.ReadFile(p); e == nil {
		if e = json.Unmarshal(b, &r.identity); e != nil {
			return nil, fmt.Errorf("read AirPlay identity: %w", e)
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return nil, fmt.Errorf("read AirPlay identity: %w", e)
	}
	if r.identity.ID == "" {
		r.identity.ID = strings.ToUpper(airplay.Identity())
	}
	if id, err := hex.DecodeString(r.identity.ID); err != nil || len(id) != 8 {
		return nil, errors.New("invalid saved AirPlay sender identity")
	}
	if r.identity.Credentials == nil {
		r.identity.Credentials = map[string]airplay.Credentials{}
	}
	if e := r.saveIdentity(); e != nil {
		return nil, fmt.Errorf("save AirPlay identity: %w", e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.stopDiscovery = cancel
	r.discoveryDone = make(chan struct{})
	r.wg.Add(2)
	go func() {
		defer r.wg.Done()
		defer close(r.discoveryDone)
		airplay.Browse(ctx, func(devices map[string]airplay.Device) {
			r.mu.Lock()
			r.devices = devices
			r.mu.Unlock()
		})
	}()
	go r.loop()
	return r, nil
}
func atomicJSON(path string, value any) error {
	b, e := json.Marshal(value)
	if e != nil {
		return e
	}
	if e = os.WriteFile(path+".tmp", b, 0600); e != nil {
		return e
	}
	return os.Rename(path+".tmp", path)
}

// commands serializes persisted state, pairing and playback transitions. mu
// only protects snapshots/progress, and is never held across network I/O.
func (r *Remote) persist() error {
	r.mu.Lock()
	saved := r.saved
	saved.Queue = append([]string{}, saved.Queue...)
	saved.ShuffleVisited = append([]string{}, saved.ShuffleVisited...)
	r.mu.Unlock()
	return atomicJSON(filepath.Join(r.app.config.DataDir, "remote.json"), saved)
}
func (r *Remote) saveIdentity() error {
	return atomicJSON(filepath.Join(r.app.config.DataDir, "airplay-identity.json"), r.identity)
}
func (r *Remote) cancelPlayback() {
	r.releaseHeld(false)
	r.interruptPlayback(false)
}

func (r *Remote) releaseHeld(expiredOnly bool) bool {
	r.heldRelease.Lock()
	defer r.heldRelease.Unlock()
	r.mu.Lock()
	trace := r.trace
	var held resumableSession
	if !expiredOnly || !time.Now().Before(r.holdUntil) {
		held, r.held = r.held, nil
	}
	available := r.held != nil
	r.mu.Unlock()
	if held != nil {
		reason := "invalidated"
		if expiredOnly {
			reason = "hold_expired"
		}
		trace.Log("release_held", time.Now(), "reason=%s", reason)
		held.Close()
	}
	return available
}

func (r *Remote) interruptPlayback(keep bool) {
	r.mu.Lock()
	r.generation++
	trace := r.trace
	started := time.Now()
	cancel, session, done := r.cancel, r.session, r.workerDone
	r.cancel = nil
	r.session = nil
	if len(r.saved.Queue) > 0 {
		r.state = "pause"
	} else {
		r.state = "stop"
	}
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if reusable, ok := session.(resumableSession); keep && ok {
		// Wait for the packet writer to relinquish its sequence numbers. If it
		// is blocked in receiver I/O, close the connection promptly instead.
		select {
		case <-done:
			err := reusable.Flush()
			trace.Log("flush", started, "err=%v", err)
			if err == nil {
				r.mu.Lock()
				r.held = reusable
				r.holdUntil = time.Now().Add(30 * time.Second)
				r.mu.Unlock()
				return
			}
			trace.Log("release_session", started, "reason=flush_failed err=%v", err)
		case <-time.After(100 * time.Millisecond):
			trace.Log("release_session", started, "reason=writer_timeout")
		}
	}
	if session != nil {
		session.Close()
	}
}
func (r *Remote) Close() {
	r.commands.Lock()
	if r.closed {
		r.commands.Unlock()
		return
	}
	r.closed = true
	close(r.done)
	r.stopDiscovery()
	r.cancelPlayback()
	if r.pairExpiry != nil {
		r.pairExpiry.Stop()
	}
	if r.pair != nil {
		r.pair.Close()
	}
	_ = r.persist()
	r.commands.Unlock()
	r.wg.Wait()
}
func (r *Remote) loop() {
	defer r.wg.Done()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	persistAt := time.Now()
	for {
		select {
		case <-r.done:
			return
		case event := <-r.end:
			r.commands.Lock()
			r.mu.Lock()
			valid := !r.closed && event.generation == r.generation
			r.mu.Unlock()
			if valid {
				r.cancelPlayback()
				r.mu.Lock()
				if event.err != nil {
					r.lastError = event.err.Error()
					r.mu.Unlock()
					if r.skipFailed(event.err) {
						_ = r.startWithPolicy()
					}
					r.mu.Lock()
				} else {
					r.failed = nil
					// Honor an expired deadline at EOF even before the timer's next tick.
					if r.saved.Deadline > 0 && time.Now().UnixMilli() >= r.saved.Deadline {
						r.saved.Deadline = 0
						r.saved.Waiting = true
					}
					r.saved.Position = 0
					r.resetHistoryLocked(0)
					if r.saved.Waiting {
						r.saved.Waiting = false
						r.state = "pause"
					} else if r.advanceLocked(false) {
						r.mu.Unlock()
						startErr := r.startWithPolicy()
						r.mu.Lock()
						if startErr != nil {
							r.lastError = startErr.Error()
							r.state = "pause"
						}
					} else {
						r.state = "stop"
					}
				}
				r.mu.Unlock()
				_ = r.persist()
			}
			r.commands.Unlock()
		case <-tick.C:
			r.commands.Lock()
			r.releaseHeld(true)
			r.mu.Lock()
			pause := false
			if r.saved.Deadline > 0 && time.Now().UnixMilli() >= r.saved.Deadline {
				r.saved.Deadline = 0
				if r.saved.Finish && (r.state == "play" || r.state == "loading") {
					r.saved.Waiting = true
				} else {
					pause = true
					r.saved.Waiting = false
				}
			}
			r.mu.Unlock()
			if pause {
				r.cancelPlayback()
			}
			if time.Since(persistAt) > 5*time.Second || pause {
				_ = r.persist()
				persistAt = time.Now()
			}
			r.commands.Unlock()
		}
	}
}
func (r *Remote) resetHistoryLocked(position int) {
	r.saved.PlaybackSession = newID()
	r.saved.Listened = 0
	r.saved.Counted = false
	r.saved.Seeked = position > 0
}
func (r *Remote) advanceLocked(manual bool) bool {
	n := len(r.saved.Queue)
	if n == 0 {
		return false
	}
	if !manual && r.saved.Repeat == "single" {
		return true
	}
	if r.saved.Shuffle {
		return r.advanceShuffleLocked()
	}
	if r.saved.Index+1 < n {
		r.saved.Index++
		r.markShuffleLocked()
		return true
	}
	if r.saved.Repeat == "all" {
		r.saved.Index = 0
		r.resetShuffleLocked()
		return true
	}
	return false
}
func (r *Remote) Outputs(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	devices := make([]airplay.Device, 0, len(r.devices))
	for _, d := range r.devices {
		d.Selected = d.ID == r.saved.Output
		if _, ok := r.identity.Credentials[d.ID]; ok {
			d.RequiresAuth = false
		}
		d.RequiresAuth = d.RequiresAuth || r.pairingRequired[d.ID]
		devices = append(devices, d)
	}
	r.mu.Unlock()
	sort.Slice(devices, func(i, j int) bool {
		if devices[i].Name == devices[j].Name {
			return devices[i].ID < devices[j].ID
		}
		return devices[i].Name < devices[j].Name
	})
	w.Header().Set("Cache-Control", "no-store")

	respond(w, 200, map[string]any{"outputs": devices, "protocols": []string{"airplay1", "airplay2"}, "maxSelected": 1})
}
func (r *Remote) Status(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	saved := r.saved
	saved.Queue = append([]string{}, saved.Queue...)
	saved.ShuffleVisited = append([]string{}, saved.ShuffleVisited...)
	state, lastError := r.state, r.lastError
	protocol := "airplay2"
	if r.devices[saved.Output].Type == "AirPlay 1" {
		protocol = "airplay1"
	}
	var volume any
	if r.volumeKnown {
		volume = saved.Volume
	}
	r.mu.Unlock()
	data, _ := json.Marshal(saved.Queue)
	version := fmt.Sprintf("%x", sha256.Sum256(data))
	length := float64(0)
	if saved.Index < len(saved.Queue) {
		if tracks := r.app.store.Tracks([]string{saved.Queue[saved.Index]}); len(tracks) > 0 {
			length = tracks[0].Duration * 1000
		}
	}
	result := map[string]any{"configured": true, "protocol": protocol, "player": map[string]any{"state": state, "item_progress_ms": saved.Position, "item_length_ms": length, "repeat": saved.Repeat, "shuffle": saved.Shuffle, "volume": volume}, "error": lastError, "deadline": saved.Deadline, "waiting": saved.Waiting, "finish": saved.Finish, "index": saved.Index, "gainContext": saved.GainContext, "playedIds": saved.ShuffleVisited, "queueVersion": version, "outputId": saved.Output, "audioParameters": map[string]any{"ruleSet": "", "gain": remoteGainMode(saved), "preamp": saved.Preamp, "protect": saved.Protect}, "failure": saved.Failure, "replayGain": map[string]any{"gain": saved.Gain, "preamp": saved.Preamp, "protect": saved.Protect}, "transportFormat": map[string]any{"codec": "alac", "sampleRate": airplay.SampleRate, "bitDepth": 16, "channels": 2}}
	if req.URL.Query().Get("queueVersion") != version {
		result["queue"] = r.app.store.resolvedTracks(saved.Queue)
	}
	respond(w, 200, result)
}
func (r *Remote) start() error {
	started := time.Now()
	r.mu.Lock()
	saved := cloneRemoteSaved(r.saved)
	device, ok := r.devices[saved.Output]
	cred, paired := r.identity.Credentials[saved.Output]
	identity := r.identity.ID
	r.mu.Unlock()
	if saved.Output == "" {
		return errors.New("select one AirPlay output first")
	}
	if !ok {
		return errors.New("selected AirPlay output is unavailable; refresh devices")
	}
	if device.UnsupportedReason != "" {
		return errors.New(device.UnsupportedReason)
	}
	if saved.Index < 0 || saved.Index >= len(saved.Queue) {
		return errors.New("queue is empty")
	}
	trackID := saved.Queue[saved.Index]
	track, path, e := trackFromState(r.app.store.TrackState(trackID), trackID)
	if e != nil {
		return remoteTrackError{e}
	}
	if track.Duration > 0 && float64(saved.Position) >= track.Duration*1000 {
		return errors.New("seek position is beyond track duration")
	}
	if device.RequiresAuth && !paired {
		return errors.New("AirPlay output requires pairing; start pairing and enter its PIN")
	}
	r.interruptPlayback(false)
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	if r.saved.PlaybackSession == "" {
		r.resetHistoryLocked(saved.Position)
	}
	saved.PlaybackSession = r.saved.PlaybackSession
	r.cancel = cancel
	done := make(chan struct{})
	r.workerDone = done
	r.state = "loading"
	r.lastError = ""
	generation := r.generation
	if r.app.config.AirPlayTrace {
		ctx = airplay.WithPlaybackTrace(ctx, device.ID, trackID, generation, started)
	}
	trace := airplay.TraceFrom(ctx)
	r.trace = trace
	r.mu.Unlock()
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(done)
		r.playback.Lock()
		defer r.playback.Unlock()
		trace.Log("worker_ready", started, "")
		wasHeld := false
		if ctx.Err() != nil {
			return
		}
		var listened time.Duration
		queueHandled := false
		playID := saved.PlaybackSession
		counted := saved.Counted
		skipArtwork := !r.app.config.AirPlayArtwork
		var artwork []byte
		if !skipArtwork {
			artworkStart := time.Now()
			var artworkErr error
			artwork, artworkErr = remoteArtwork(r.app.cachedArtworkPath(track.ArtworkRevision))
			trace.Log("read_artwork", artworkStart, "err=%v", artworkErr)
			if artworkErr != nil {
				log.Printf("AirPlay artwork for track %s: %v", track.ID, artworkErr)
			}
		}
		play := func() error {
			queueHandled = false
			var credentials *airplay.Credentials
			if paired {
				credentials = &cred
			}
			session, reused, pcm, release, e := r.prepareStart(ctx, track, path, saved, generation, func(ctx context.Context) (remoteSession, error) {
				return r.connect(ctx, device, identity, credentials)
			})
			if e != nil {
				return e
			}
			wasHeld = reused
			release = sync.OnceFunc(release)
			defer release()
			r.mu.Lock()
			volume := r.saved.Volume
			setVolume := r.volumePending
			r.mu.Unlock()
			defer func() {
				r.mu.Lock()
				owned := r.session == session && generation == r.generation
				if owned {
					r.session = nil
				}
				r.mu.Unlock()
				if owned {
					session.Close()
				}
			}()
			if reused {
				start := time.Now()
				err := session.(resumableSession).Resume()
				trace.Log("resume", start, "err=%v", err)
				if err != nil {
					return fmt.Errorf("%w: %w", airplay.ErrSessionNotStarted, err)
				}
			}
			start := time.Now()
			e = session.Metadata(airplay.TrackMetadata{PlaybackID: playID, HasArtwork: !skipArtwork && len(artwork) > 0, ID: track.ID, Title: track.Title, Artist: track.Artist, Album: track.Album, AlbumArtist: track.AlbumArtist, Number: track.Number, Disc: track.Disc, Duration: time.Duration(track.Duration * float64(time.Second)), Position: time.Duration(saved.Position) * time.Millisecond})
			trace.Log("metadata", start, "reused=%t err=%v", reused, e)
			if e != nil {
				if reused {
					return fmt.Errorf("%w: %w", airplay.ErrSessionNotStarted, e)
				}
				return e
			}
			if !skipArtwork {
				start = time.Now()
				artworkErr := session.Artwork(artwork)
				trace.Log("artwork", start, "err=%v", artworkErr)
				if artworkErr != nil {
					log.Printf("AirPlay artwork for track %s was not accepted: %v", track.ID, artworkErr)
					if errors.Is(artworkErr, airplay.ErrArtworkTransport) {
						skipArtwork = true
						return artworkErr
					}
				}
			}
			if setVolume {
				start = time.Now()
				e = session.Volume(volume)
				trace.Log("volume", start, "err=%v", e)
				if e != nil {
					if reused {
						return fmt.Errorf("%w: %w", airplay.ErrSessionNotStarted, e)
					}
					return e
				}
				r.mu.Lock()
				r.volumePending = false
				r.mu.Unlock()
			}
			if continuous, ok := session.(continuousSession); ok {
				queueHandled = true
				return r.streamQueue(ctx, continuous, pcm, release, track, saved, generation, skipArtwork)
			}
			r.prefetchNext(ctx, generation)
			e = session.Stream(ctx, pcm, func(position time.Duration) {
				listened = position
				r.mu.Lock()
				if generation == r.generation {
					r.state = "play"
					r.saved.Position = saved.Position + int(position.Milliseconds())
					r.saved.Listened = saved.Listened + position.Seconds()
				}
				r.mu.Unlock()
				if !counted && saved.Listened+position.Seconds() >= 15 {
					counted = r.app.store.RecordPlayed(track.ID, playID, saved.Listened+position.Seconds(), false, saved.Seeked, time.Now()) == nil
					r.mu.Lock()
					if generation == r.generation {
						r.saved.Counted = counted
					}
					r.mu.Unlock()
				}
			})
			if e != nil {
				return e
			}
			return nil
		}
		err := play()
		var sourceErr remoteTrackError
		if !errors.As(err, &sourceErr) && (errors.Is(err, airplay.ErrSessionNotStarted) || (!queueHandled && errors.Is(err, airplay.ErrArtworkTransport))) && ctx.Err() == nil {
			trace.Log("reconnect", time.Now(), "reused=%t reason=%v", wasHeld, err)
			if !wasHeld {
				select {
				case <-ctx.Done():
					return
				case <-time.After(500 * time.Millisecond):
				}
			}
			err = play()
		}
		if err == nil && !counted && !queueHandled {
			_ = r.app.store.RecordPlayed(track.ID, playID, saved.Listened+listened.Seconds(), true, saved.Seeked, time.Now())
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			trackID, position := track.ID, saved.Position+int(listened.Milliseconds())
			if queueHandled {
				r.mu.Lock()
				if r.saved.Index >= 0 && r.saved.Index < len(r.saved.Queue) {
					trackID, position = r.saved.Queue[r.saved.Index], r.saved.Position
				}
				r.mu.Unlock()
			}
			log.Printf("AirPlay playback failed: output=%s address=%s track=%s position_ms=%d: %s", device.ID, device.Address, trackID, position, airplay.Diagnostic(err))
		}
		select {
		case r.end <- remoteEnd{generation, err}:
		case <-ctx.Done():
		case <-r.done:
		}
	}()
	return nil
}

type remoteCommand struct {
	Action      string   `json:"action"`
	Failure     string   `json:"failure"`
	Playing     *bool    `json:"playing"`
	IDs         []string `json:"ids"`
	Outputs     []string `json:"outputs"`
	Index       int      `json:"index"`
	Position    int      `json:"position"`
	Volume      int      `json:"volume"`
	Gain        string   `json:"gain"`
	GainContext string   `json:"gainContext"`
	Preamp      float64  `json:"preamp"`
	Protect     bool     `json:"protect"`
	Deadline    int64    `json:"deadline"`
	Finish      bool     `json:"finish"`
	Repeat      string   `json:"repeat"`
	Shuffle     bool     `json:"shuffle"`
	PIN         string   `json:"pin"`
	OutputID    string   `json:"outputId"`
}

func (r *Remote) Command(w http.ResponseWriter, req *http.Request) {
	var b remoteCommand
	if !decode(w, req, &b) {
		return
	}
	r.commands.Lock()
	defer r.commands.Unlock()
	if r.closed {
		respond(w, 503, map[string]string{"error": "server is shutting down"})
		return
	}
	e := r.command(b)
	if e == nil {
		e = r.persist()
	}
	if e != nil {
		r.mu.Lock()
		r.lastError = e.Error()
		r.mu.Unlock()
		_ = r.persist()
		respond(w, 400, map[string]string{"error": e.Error()})
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}
func (r *Remote) command(b remoteCommand) error {
	r.mu.Lock()
	saved := r.saved
	trace := r.trace
	playing := r.state == "play" || r.state == "loading"
	r.mu.Unlock()
	trace.Log("command", time.Now(), "action=%q", b.Action)
	if b.Action == "start" || b.Action == "play" || b.Action == "select" || b.Action == "next" || b.Action == "previous" {
		r.mu.Lock()
		r.failed = nil
		r.mu.Unlock()
	}
	validate := func(ids []string) error {
		if len(ids) > 10000 {
			return errors.New("queue exceeds 10000 tracks")
		}
		st := r.app.store.snapshot()
		if b.Action == "start" && saved.Failure == "skip" {
			known := make(map[string]bool, len(st.Tracks))
			for _, track := range st.Tracks {
				known[track.ID] = true
			}
			for _, id := range ids {
				if !known[id] {
					return errors.New("track unavailable")
				}
			}
			// Resolve files at playback time so a stale/missing file can be skipped.
			return nil
		}
		for _, id := range ids {
			if _, _, e := trackFromState(st, id); e != nil {
				return e
			}
		}
		return nil
	}
	switch b.Action {
	case "outputs":
		if len(b.Outputs) > 1 {
			return errors.New("only one AirPlay output can be selected")
		}
		id := ""
		if len(b.Outputs) == 1 {
			id = b.Outputs[0]
			if saved.Output == id {
				return nil
			}
			r.mu.Lock()
			device, ok := r.devices[id]
			r.mu.Unlock()
			if !ok {
				return errors.New("output not found; refresh devices")
			}
			if device.UnsupportedReason != "" {
				return errors.New(device.UnsupportedReason)
			}
		}
		{
			r.cancelPlayback()
			r.mu.Lock()
			r.saved.Output = id
			r.saved.Position = 0
			r.saved.Deadline = 0
			r.saved.Waiting = false
			r.saved.Finish = false
			r.resetHistoryLocked(0)
			r.state = "stop"
			r.lastError = ""
			r.volumeKnown = false
			r.volumePending = false
			device := r.devices[id]
			identity := r.identity.ID
			cred, paired := r.identity.Credentials[id]
			r.mu.Unlock()
			if id != "" {
				var credentials *airplay.Credentials
				if paired {
					credentials = &cred
				}
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				volume, err := r.readVolume(ctx, device, identity, credentials)
				cancel()
				r.mu.Lock()
				if err == nil {
					r.saved.Volume = volume
					r.volumeKnown = true
				} else {
					r.lastError = "Could not read output volume: " + err.Error()
					if errors.Is(err, airplay.ErrPairingRequired) {
						r.pairingRequired[id] = true
					}
				}
				r.mu.Unlock()
			}
		}
	case "pair":
		return r.pairDevice(b)
	case "start":
		if len(b.IDs) == 0 || b.Index < 0 || b.Index >= len(b.IDs) || b.Position < 0 {
			return errors.New("invalid queue or position")
		}
		if e := validate(b.IDs); e != nil {
			return e
		}
		autoplay := b.Playing == nil || *b.Playing
		if autoplay {
			r.interruptPlayback(true)
		} else {
			r.cancelPlayback()
		}
		r.mu.Lock()
		r.saved.Queue = append([]string{}, b.IDs...)
		r.saved.Index = b.Index
		r.resetShuffleLocked()
		r.saved.Position = b.Position
		r.resetHistoryLocked(b.Position)
		r.saved.GainContext = "track"
		if b.GainContext == "album" {
			r.saved.GainContext = "album"
		}
		r.saved.Waiting = false
		r.state = "pause"
		r.lastError = ""
		r.mu.Unlock()
		if autoplay {
			return r.startWithPolicy()
		}
	case "play":
		return r.startWithPolicy()
	case "pause":
		r.interruptPlayback(true)
	case "local":
		r.cancelPlayback()
		r.mu.Lock()
		r.saved.Deadline = 0
		r.saved.Waiting = false
		r.saved.Finish = false
		r.mu.Unlock()
	case "stop":
		r.cancelPlayback()
		r.mu.Lock()
		r.state = "stop"
		r.saved.Position = 0
		r.saved.Deadline = 0
		r.saved.Finish = false
		r.saved.Waiting = false
		r.resetHistoryLocked(0)
		r.mu.Unlock()
	case "clear":
		r.cancelPlayback()
		r.mu.Lock()
		r.saved.Queue = []string{}
		r.resetShuffleLocked()
		r.saved.Index = 0
		r.saved.Position = 0
		r.saved.Deadline = 0
		r.saved.Finish = false
		r.saved.Waiting = false
		r.state = "stop"
		r.lastError = ""
		r.mu.Unlock()
	case "seek":
		if b.Position < 0 {
			return errors.New("invalid seek position")
		}
		if saved.Index >= len(saved.Queue) {
			return errors.New("queue is empty")
		}
		tracks := r.app.store.Tracks([]string{saved.Queue[saved.Index]})
		if len(tracks) > 0 && tracks[0].Duration > 0 && float64(b.Position) >= tracks[0].Duration*1000 {
			return errors.New("seek position is beyond track duration")
		}
		if b.Position == 0 {
			r.interruptPlayback(true)
		} else {
			r.cancelPlayback()
		}
		r.mu.Lock()
		r.saved.Position = b.Position
		r.saved.Seeked = true
		r.mu.Unlock()
		if playing {
			return r.startWithPolicy()
		}
	case "select", "next", "previous":
		index := b.Index
		if b.Action == "previous" {
			index = max(0, saved.Index-1)
		}
		if b.Action == "next" {
			r.mu.Lock()
			ok := r.advanceLocked(true)
			index = r.saved.Index
			r.mu.Unlock()
			if !ok {
				r.cancelPlayback()
				return nil
			}
		}
		if index < 0 || index >= len(saved.Queue) {
			return errors.New("invalid queue index")
		}
		r.interruptPlayback(true)
		r.mu.Lock()
		r.saved.Index = index
		r.markShuffleLocked()
		r.resetHistoryLocked(0)
		r.saved.Position = 0
		r.saved.Waiting = false
		r.mu.Unlock()
		return r.startWithPolicy()
	case "append":
		if len(saved.Queue)+len(b.IDs) > 10000 {
			return errors.New("queue exceeds 10000 tracks")
		}
		if e := validate(b.IDs); e != nil {
			return e
		}
		position := b.Position
		if position < 0 || position > len(saved.Queue) {
			position = len(saved.Queue)
		}
		r.mu.Lock()
		q := append([]string{}, r.saved.Queue[:position]...)
		q = append(q, b.IDs...)
		q = append(q, r.saved.Queue[position:]...)
		r.saved.Queue = q
		if len(saved.Queue) > 0 && position <= r.saved.Index {
			r.saved.Index += len(b.IDs)
		}
		if len(saved.Queue) == 0 {
			r.resetShuffleLocked()
		}
		r.mu.Unlock()
	case "move":
		if b.Index < 0 || b.Index >= len(saved.Queue) || b.Position < 0 || b.Position >= len(saved.Queue) {
			return errors.New("invalid queue position")
		}
		r.mu.Lock()
		q := r.saved.Queue
		id := q[b.Index]
		q = append(q[:b.Index], q[b.Index+1:]...)
		q = append(q, "")
		copy(q[b.Position+1:], q[b.Position:])
		q[b.Position] = id
		r.saved.Queue = q
		if r.saved.Index == b.Index {
			r.saved.Index = b.Position
		} else if b.Index < r.saved.Index && b.Position >= r.saved.Index {
			r.saved.Index--
		} else if b.Index > r.saved.Index && b.Position <= r.saved.Index {
			r.saved.Index++
		}
		r.mu.Unlock()
	case "remove":
		if b.Index < 0 || b.Index >= len(saved.Queue) {
			return errors.New("invalid queue index")
		}
		current := b.Index == saved.Index
		if current {
			r.cancelPlayback()
		}
		r.mu.Lock()
		r.saved.Queue = append(r.saved.Queue[:b.Index], r.saved.Queue[b.Index+1:]...)
		if b.Index < r.saved.Index {
			r.saved.Index--
		}
		if current {
			r.saved.Index = min(r.saved.Index, max(0, len(r.saved.Queue)-1))
			if r.saved.Shuffle && len(r.saved.Queue) > 0 {
				if !r.advanceShuffleLocked() {
					playing = false
				}
			}
			r.resetHistoryLocked(0)
			r.saved.Position = 0
			r.saved.Waiting = false
		}
		empty := len(r.saved.Queue) == 0
		if empty {
			r.state = "stop"
		}
		r.mu.Unlock()
		if current && playing && !empty {
			return r.startWithPolicy()
		}
	case "volume":
		if b.Volume < 0 || b.Volume > 100 {
			return errors.New("volume must be between 0 and 100")
		}
		r.mu.Lock()
		session := r.session
		r.mu.Unlock()
		if session != nil {
			if e := session.Volume(b.Volume); e != nil {
				return e
			}
		}
		r.mu.Lock()
		r.saved.Volume = b.Volume
		r.volumeKnown = true
		r.volumePending = session == nil
		r.mu.Unlock()
	case "repeat":
		if b.Repeat != "off" && b.Repeat != "all" && b.Repeat != "single" {
			return errors.New("invalid repeat mode")
		}
		r.mu.Lock()
		r.saved.Repeat = b.Repeat
		r.mu.Unlock()
	case "shuffle":
		r.mu.Lock()
		if r.saved.Shuffle != b.Shuffle {
			r.saved.Shuffle = b.Shuffle
			r.resetShuffleLocked()
		}
		r.mu.Unlock()
	case "failure":
		settings := r.app.currentPlaybackSettings()
		settings.Failure = b.Failure
		return r.app.savePlaybackSettings(settings)
	case "gain":
		settings := r.app.currentPlaybackSettings()
		settings.Gain, settings.Preamp, settings.Protect = b.Gain, b.Preamp, b.Protect
		return r.app.savePlaybackSettings(settings)
	case "timer":
		if b.Deadline < 0 {
			return errors.New("invalid timer deadline")
		}
		r.mu.Lock()
		r.saved.Deadline = b.Deadline
		r.saved.Finish = b.Finish
		r.saved.Waiting = b.Finish && b.Deadline == 0
		r.mu.Unlock()
	default:
		return errors.New("unknown remote command")
	}
	// Queue/policy edits invalidate already buffered successors. Restart at the
	// audible position rather than letting a previously planned track leak through.
	switch b.Action {
	case "append", "move", "remove", "shuffle", "timer":
		r.mu.Lock()
		_, continuous := r.session.(continuousSession)
		r.mu.Unlock()
		if playing && continuous {
			return r.startWithPolicy()
		}
	}
	return nil
}
func (r *Remote) pairDevice(b remoteCommand) error {
	if b.PIN == "" {
		r.mu.Lock()
		device, ok := r.devices[b.OutputID]
		id := r.identity.ID
		r.mu.Unlock()
		if !ok {
			return errors.New("output not found; refresh devices")
		}
		if device.UnsupportedReason != "" {
			return errors.New(device.UnsupportedReason)
		}
		if r.pair != nil {
			r.pair.Close()
			r.pair = nil
		}
		if r.pairExpiry != nil {
			r.pairExpiry.Stop()
		}
		if device.Type == "AirPlay 1" {
			return errors.New("AirPlay 1 PIN pairing is not supported")
		}
		p, e := airplay.BeginPair(device, id)
		if e != nil {
			return e
		}
		r.pair = p
		r.pairID = b.OutputID
		r.pairExpiry = time.AfterFunc(2*time.Minute, func() {
			r.commands.Lock()
			defer r.commands.Unlock()
			if r.pair == p {
				p.Close()
				r.pair = nil
			}
		})
		return nil
	}
	if r.pair == nil || r.pairID != b.OutputID {
		return errors.New("start pairing with an empty PIN first")
	}
	p := r.pair
	r.pair = nil
	r.pairExpiry.Stop()
	cred, e := p.Finish(b.PIN)
	if e != nil {
		return e
	}
	r.mu.Lock()
	r.identity.Credentials[b.OutputID] = cred
	delete(r.pairingRequired, b.OutputID)
	r.mu.Unlock()
	return r.saveIdentity()
}

func remoteGainMode(saved RemoteSaved) string {
	if saved.Gain == "auto" {
		if saved.GainContext == "album" {
			return "album"
		}
		return "track"
	}
	return saved.Gain
}

// startWithPolicy handles synchronous source failures as well as async stream errors.
func (r *Remote) startWithPolicy() error {
	for {
		err := r.start()
		if err == nil {
			return nil
		}
		r.cancelPlayback()
		if !r.skipFailed(err) {
			return err
		}
	}
}

func (r *Remote) skipFailed(err error) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastError = err.Error()
	if errors.Is(err, airplay.ErrPairingRequired) {
		r.pairingRequired[r.saved.Output] = true
		return false
	}
	var trackError remoteTrackError
	if !errors.As(err, &trackError) {
		return false
	}
	if r.saved.Failure != "skip" || r.saved.Waiting || (r.saved.Deadline > 0 && time.Now().UnixMilli() >= r.saved.Deadline) {
		return false
	}
	if len(r.saved.Queue) == 0 || r.saved.Index >= len(r.saved.Queue) {
		return false
	}
	if r.failed == nil {
		r.failed = map[string]bool{}
	}
	r.failed[r.saved.Queue[r.saved.Index]] = true
	for i := 0; i < len(r.saved.Queue); i++ {
		if !r.advanceLocked(true) {
			break
		}
		if !r.failed[r.saved.Queue[r.saved.Index]] {
			r.saved.Position = 0
			r.resetHistoryLocked(0)
			return true
		}
	}
	r.state = "stop"
	return false
}
