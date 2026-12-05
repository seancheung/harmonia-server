package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/harmonia/harmonia-server/internal/airplay"
)

type testAirplaySession struct {
	streamError           error
	artworkError          error
	artworkCalls          int
	artwork               []byte
	metadata              airplay.TrackMetadata
	volumeWrites          []int
	progress              time.Duration
	done, finish, started chan struct{}
	once                  sync.Once
}

func (s *testAirplaySession) Close() { s.once.Do(func() { close(s.done) }) }
func (s *testAirplaySession) Volume(v int) error {
	s.volumeWrites = append(s.volumeWrites, v)
	return nil
}
func (s *testAirplaySession) Metadata(m airplay.TrackMetadata) error { s.metadata = m; return nil }
func (s *testAirplaySession) Artwork(b []byte) error {
	s.artworkCalls++
	s.artwork = append([]byte(nil), b...)
	return s.artworkError
}
func (s *testAirplaySession) Stream(ctx context.Context, reader io.Reader, progress func(time.Duration)) error {
	if s.streamError != nil {
		return s.streamError
	}
	if _, e := io.Copy(io.Discard, reader); e != nil {
		return e
	}
	position := s.progress
	if position == 0 {
		position = 250 * time.Millisecond
	}
	progress(position)
	close(s.started)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return context.Canceled
	case <-s.finish:
		return nil
	}
}
func remoteFixture(t *testing.T) (*App, chan *testAirplaySession) {
	t.Helper()
	a := testApp(t)
	a.remote.stopDiscovery()
	<-a.remote.discoveryDone
	root := t.TempDir()
	fixture(t, filepath.Join(root, "track.wav"), "Remote")
	if e := a.store.Update(func(st *State) error {
		st.Sources = []Source{{ID: "s", Path: root}}
		st.Tracks = []Track{{ID: "a", SourceID: "s", Path: "track.wav", Duration: 60}, {ID: "b", SourceID: "s", Path: "track.wav", Duration: 60}, {ID: "c", SourceID: "s", Path: "track.wav", Duration: 60}}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	a.remote.readVolume = func(context.Context, airplay.Device, string, *airplay.Credentials) (int, error) { return 23, nil }
	sessions := make(chan *testAirplaySession, 16)
	a.remote.connect = func(context.Context, airplay.Device, string, *airplay.Credentials) (remoteSession, error) {
		s := &testAirplaySession{done: make(chan struct{}), finish: make(chan struct{}), started: make(chan struct{})}
		sessions <- s
		return s, nil
	}
	a.remote.mu.Lock()
	a.remote.devices["speaker"] = airplay.Device{ID: "speaker"}
	a.remote.mu.Unlock()
	remoteOK(t, a, map[string]any{"action": "outputs", "outputs": []string{"speaker"}})
	return a, sessions
}
func remoteOK(t *testing.T, a *App, b any) {
	t.Helper()
	res := request(t, a, "POST", "/api/remote", b)
	if res.Code != 200 {
		t.Fatalf("remote command: %d %s", res.Code, res.Body.String())
	}
}
func awaitSession(t *testing.T, sessions <-chan *testAirplaySession) *testAirplaySession {
	t.Helper()
	select {
	case s := <-sessions:
		select {
		case <-s.started:
			return s
		case <-time.After(5 * time.Second):
			t.Fatal("stream not started")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session not connected")
	}
	return nil
}
func remoteWait(t *testing.T, r *Remote, condition func() bool) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		r.mu.Lock()
		ok := condition()
		r.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("remote state did not converge")
}
func TestRemoteShuffleAutomaticPlayback(t *testing.T) {
	a, sessions := remoteFixture(t)
	remoteOK(t, a, map[string]any{"action": "shuffle", "shuffle": true})
	remoteOK(t, a, map[string]any{"action": "repeat", "repeat": "all"})
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b", "c"}, "index": 0})
	last := ""
	for round := 0; round < 2; round++ {
		seen := map[string]bool{}
		for i := 0; i < 3; i++ {
			session := awaitSession(t, sessions)
			id := session.metadata.ID
			if seen[id] || id == last {
				t.Fatalf("round %d repeated %s", round, id)
			}
			seen[id] = true
			last = id
			if round == 1 && i == 2 {
				remoteOK(t, a, map[string]any{"action": "repeat", "repeat": "off"})
			}
			close(session.finish)
		}
	}
	remoteWait(t, a.remote, func() bool { return a.remote.state == "stop" })
}

func TestRemoteSingleDevicePausedTransferAndSeek(t *testing.T) {
	a, sessions := remoteFixture(t)
	extendRemoteAudio(t, a)
	res := request(t, a, "POST", "/api/remote", map[string]any{"action": "outputs", "outputs": []string{"speaker", "other"}})
	if res.Code != 400 {
		t.Fatal("accepted multiroom")
	}
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b"}, "index": 1, "position": 12500, "playing": false})
	select {
	case <-sessions:
		t.Fatal("paused transfer opened a session")
	default:
	}
	remoteWait(t, a.remote, func() bool {
		return a.remote.state == "pause" && a.remote.saved.Position == 12500 && a.remote.saved.Index == 1
	})
	remoteOK(t, a, map[string]any{"action": "play"})
	s := awaitSession(t, sessions)
	remoteOK(t, a, map[string]any{"action": "pause"})
	select {
	case <-s.done:
	default:
		t.Fatal("pause leaked session")
	}
	remoteOK(t, a, map[string]any{"action": "seek", "position": 20000})
	remoteWait(t, a.remote, func() bool { return a.remote.saved.Position == 20000 && a.remote.state == "pause" })
	res = request(t, a, "POST", "/api/remote", map[string]any{"action": "seek", "position": -1})
	if res.Code != 400 {
		t.Fatal("negative seek accepted")
	}
	remoteOK(t, a, map[string]any{"action": "clear"})
	remoteWait(t, a.remote, func() bool { return a.remote.state == "stop" && len(a.remote.saved.Queue) == 0 })
}
func TestRemoteQueueEditsKeepCurrentOccurrence(t *testing.T) {
	a, _ := remoteFixture(t)
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b", "a"}, "index": 2, "playing": false})
	remoteOK(t, a, map[string]any{"action": "append", "ids": []string{"c"}, "position": 0})
	remoteOK(t, a, map[string]any{"action": "move", "index": 3, "position": 1})
	remoteOK(t, a, map[string]any{"action": "remove", "index": 0})
	a.remote.mu.Lock()
	defer a.remote.mu.Unlock()
	if strings.Join(a.remote.saved.Queue, ",") != "a,a,b" || a.remote.saved.Index != 0 {
		t.Fatalf("queue/index changed current occurrence: %+v", a.remote.saved)
	}
}
func TestRemoteTimerStopsAtTrackEndWithoutChangingQueue(t *testing.T) {
	a, sessions := remoteFixture(t)
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b"}})
	s := awaitSession(t, sessions)
	remoteOK(t, a, map[string]any{"action": "repeat", "repeat": "all"})
	remoteOK(t, a, map[string]any{"action": "timer", "deadline": 0, "finish": true})
	select {
	case <-s.done:
		t.Fatal("timer interrupted track")
	default:
	}
	close(s.finish)
	remoteWait(t, a.remote, func() bool { return a.remote.state == "pause" && !a.remote.saved.Waiting })
	a.remote.mu.Lock()
	if len(a.remote.saved.Queue) != 2 || a.remote.saved.Index != 0 {
		t.Fatal("timer changed queue")
	}
	a.remote.mu.Unlock()
	select {
	case <-sessions:
		t.Fatal("timer started following track")
	default:
	}
}
func TestRemoteNaturalAdvanceAndDeadline(t *testing.T) {
	a, sessions := remoteFixture(t)
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b"}})
	s := awaitSession(t, sessions)
	close(s.finish)
	s = awaitSession(t, sessions)
	remoteWait(t, a.remote, func() bool { return a.remote.saved.Index == 1 })
	remoteOK(t, a, map[string]any{"action": "timer", "deadline": time.Now().Add(-time.Second).UnixMilli()})
	remoteWait(t, a.remote, func() bool { return a.remote.state == "pause" })
	select {
	case <-s.done:
	case <-time.After(time.Second):
		t.Fatal("deadline leaked transport")
	}
}
func TestRemoteConnectionFailureAndPersistence(t *testing.T) {
	a, _ := remoteFixture(t)
	a.remote.connect = func(context.Context, airplay.Device, string, *airplay.Credentials) (remoteSession, error) {
		return nil, errors.New("pairing rejected")
	}
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a"}})
	remoteWait(t, a.remote, func() bool {
		return a.remote.state == "pause" && strings.Contains(a.remote.lastError, "pairing rejected")
	})
	res := request(t, a, "GET", "/api/remote", nil)
	var status map[string]any
	if e := json.Unmarshal(res.Body.Bytes(), &status); e != nil {
		t.Fatal(e)
	}
	if status["configured"] != true || status["protocol"] != "airplay2" {
		t.Fatal(status)
	}
	version := status["queueVersion"].(string)
	res = request(t, a, "GET", "/api/remote?queueVersion="+version, nil)
	if strings.Contains(res.Body.String(), `"queue":`) {
		t.Fatal("unchanged queue sent again")
	}
	remoteOK(t, a, map[string]any{"action": "seek", "position": 1234})
	a.remote.commands.Lock()
	if e := a.remote.persist(); e != nil {
		t.Fatal(e)
	}
	a.remote.commands.Unlock()
	b, e := os.ReadFile(filepath.Join(a.config.DataDir, "remote.json"))
	if e != nil {
		t.Fatal(e)
	}
	var saved RemoteSaved
	if e = json.Unmarshal(b, &saved); e != nil || saved.Position != 1234 {
		t.Fatal("resume not persisted", e)
	}
	res = request(t, a, "PUT", "/api/owntone-settings", map[string]string{"ruleSet": ""})
	if res.Code != 404 {
		t.Fatal("removed backend settings still exposed")
	}
}

func TestRemoteHistorySurvivesPauseAndResume(t *testing.T) {
	a, sessions := remoteFixture(t)
	extendRemoteAudio(t, a)
	a.remote.connect = func(context.Context, airplay.Device, string, *airplay.Credentials) (remoteSession, error) {
		s := &testAirplaySession{progress: 16 * time.Second, done: make(chan struct{}), finish: make(chan struct{}), started: make(chan struct{})}
		sessions <- s
		return s, nil
	}
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a"}})
	awaitSession(t, sessions)
	remoteOK(t, a, map[string]any{"action": "pause"})
	remoteOK(t, a, map[string]any{"action": "play"})
	awaitSession(t, sessions)
	remoteOK(t, a, map[string]any{"action": "pause"})
	if track := a.store.Tracks([]string{"a"})[0]; track.PlayCount != 1 {
		t.Fatalf("resume double-counted track: %d", track.PlayCount)
	}
}
func TestRemoteRejectsCorruptIdentityWithoutOverwriting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "airplay-identity.json")
	bad := []byte("{broken identity")
	if e := os.WriteFile(path, bad, 0600); e != nil {
		t.Fatal(e)
	}
	a, e := New(Config{CacheDir: t.TempDir(), DataDir: dir, FFmpeg: "ffmpeg", FFprobe: "ffprobe"})
	if e == nil {
		a.Close()
		t.Fatal("corrupt credentials accepted")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(bad) {
		t.Fatal("corrupt identity silently overwritten")
	}
}

func TestOutputSwitchStopsAndReadsVolume(t *testing.T) {
	a, sessions := remoteFixture(t)
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a"}, "playing": true})
	old := awaitSession(t, sessions)
	remoteOK(t, a, map[string]any{"action": "outputs", "outputs": []string{"speaker"}})
	select {
	case <-old.done:
		t.Fatal("joining the active output stopped its session")
	default:
	}
	a.remote.mu.Lock()
	a.remote.devices["other"] = airplay.Device{ID: "other"}
	a.remote.mu.Unlock()
	a.remote.readVolume = func(_ context.Context, d airplay.Device, _ string, _ *airplay.Credentials) (int, error) {
		select {
		case <-old.done:
		default:
			t.Error("old output still active during volume query")
		}
		if d.ID != "other" {
			t.Errorf("queried %s", d.ID)
		}
		return 67, nil
	}
	remoteOK(t, a, map[string]any{"action": "outputs", "outputs": []string{"other"}})
	a.remote.mu.Lock()
	if a.remote.state != "stop" || a.remote.saved.Position != 0 || a.remote.saved.Volume != 67 || !a.remote.volumeKnown || a.remote.volumePending {
		t.Error("output did not stop/adopt receiver volume")
	}
	a.remote.mu.Unlock()
	select {
	case <-sessions:
		t.Fatal("switch started playback")
	default:
	}
	remoteOK(t, a, map[string]any{"action": "play"})
	newSession := awaitSession(t, sessions)
	if len(newSession.volumeWrites) != 0 {
		t.Fatal("playback overwrote device volume")
	}
	a.remote.readVolume = func(context.Context, airplay.Device, string, *airplay.Credentials) (int, error) {
		return 0, errors.New("unavailable")
	}
	remoteOK(t, a, map[string]any{"action": "outputs", "outputs": []string{"speaker"}})
	status := request(t, a, "GET", "/api/remote", nil)
	var body struct {
		Player struct {
			State  string `json:"state"`
			Volume *int   `json:"volume"`
		} `json:"player"`
	}
	if err := json.Unmarshal(status.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Player.State != "stop" || body.Player.Volume != nil {
		t.Fatal("failed volume read leaked old value or resumed playback")
	}
}

func TestUnsupportedDiscoveredOutputCannotBeSelected(t *testing.T) {
	a, _ := remoteFixture(t)
	a.remote.mu.Lock()
	a.remote.devices["legacy"] = airplay.Device{ID: "legacy", UnsupportedReason: "Receiver does not advertise AirPlay 2 audio support"}
	a.remote.mu.Unlock()
	for _, command := range []map[string]any{{"action": "outputs", "outputs": []string{"legacy"}}, {"action": "pair", "outputId": "legacy", "pin": ""}} {
		response := request(t, a, "POST", "/api/remote", command)
		if response.Code != 400 {
			t.Fatalf("accepted unsupported receiver: %d", response.Code)
		}
	}
	a.remote.mu.Lock()
	defer a.remote.mu.Unlock()
	if a.remote.saved.Output != "speaker" {
		t.Fatal("invalid selection replaced current output")
	}
}

func TestOutputPairingIsShownOnlyWhenRequired(t *testing.T) {
	a, _ := remoteFixture(t)
	a.remote.mu.Lock()
	a.remote.devices = map[string]airplay.Device{}
	for _, d := range []airplay.Device{{ID: "open"}, {ID: "pin", RequiresAuth: true}, {ID: "paired", RequiresAuth: true}, {ID: "rejected"}} {
		a.remote.devices[d.ID] = d
	}
	a.remote.identity.Credentials["paired"] = airplay.Credentials{}
	a.remote.identity.Credentials["rejected"] = airplay.Credentials{}
	a.remote.pairingRequired["rejected"] = true
	a.remote.mu.Unlock()
	for i := 0; i < 2; i++ {
		response := request(t, a, "GET", "/api/outputs", nil)
		var body struct {
			Outputs []airplay.Device `json:"outputs"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Outputs) != 4 {
			t.Fatal("missing outputs")
		}
		want := map[string]bool{"open": false, "pin": true, "paired": false, "rejected": true}
		for _, device := range body.Outputs {
			if device.RequiresAuth != want[device.ID] {
				t.Fatalf("%s requires_auth=%v", device.ID, device.RequiresAuth)
			}
		}
	}
}

func TestRemoteAutomaticQueueAndManualAppend(t *testing.T) {
	a, _ := remoteFixture(t)
	if err := a.store.Update(func(st *State) error {
		base := st.Tracks[0]
		st.Tracks = nil
		for i := 0; i < 650; i++ {
			track := base
			track.ID = fmt.Sprintf("%03d", i)
			track.Title = track.ID
			st.Tracks = append(st.Tracks, track)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	res := request(t, a, "GET", browseURL("/api/queue/query", BrowseQuery{Section: "tracks", Sort: "title", Start: "500"}), nil)
	var q struct{ IDs []string }
	if err := json.Unmarshal(res.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	remoteOK(t, a, map[string]any{"action": "start", "ids": q.IDs, "index": 499, "playing": false})
	a.remote.mu.Lock()
	if len(a.remote.saved.Queue) != 500 || a.remote.saved.Queue[0] != "001" || a.remote.saved.Queue[a.remote.saved.Index] != "500" {
		t.Error("wrong AirPlay queue or start index")
	}
	a.remote.mu.Unlock()
	remoteOK(t, a, map[string]any{"action": "append", "ids": []string{"649"}, "position": 500})
	a.remote.mu.Lock()
	defer a.remote.mu.Unlock()
	if len(a.remote.saved.Queue) != 501 || a.remote.saved.Queue[500] != "649" || a.remote.saved.Index != 499 {
		t.Error("manual append was capped or moved selection")
	}
}

func TestServerGainIndependentOfPlaybackClients(t *testing.T) {
	a, _ := remoteFixture(t)
	remoteOK(t, a, map[string]any{"action": "gain", "gain": "auto", "preamp": -3.5, "protect": true})
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b"}, "index": 1, "position": 1234, "playing": false, "gainContext": "album", "gain": "off", "preamp": 20, "protect": false})
	a.remote.mu.Lock()
	saved := a.remote.saved
	a.remote.mu.Unlock()
	if saved.Gain != "auto" || saved.Preamp != -3.5 || !saved.Protect || remoteGainMode(saved) != "album" {
		t.Fatal("client overwrote server gain", saved)
	}
	remoteOK(t, a, map[string]any{"action": "gain", "gain": "track", "preamp": 2, "protect": false})
	a.remote.mu.Lock()
	updated := a.remote.saved
	a.remote.mu.Unlock()
	if updated.Index != saved.Index || updated.Position != saved.Position || updated.PlaybackSession != saved.PlaybackSession || fmt.Sprint(updated.ShuffleVisited) != fmt.Sprint(saved.ShuffleVisited) {
		t.Fatal("settings changed playback progress")
	}
	restored, err := NewRemote(a)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if restored.saved.Gain != "track" || restored.saved.Preamp != 2 || restored.saved.Protect {
		t.Fatal("server settings not persisted")
	}
	for _, body := range []map[string]any{
		{"action": "gain", "gain": "invalid", "preamp": 0},
		{"action": "gain", "gain": "off", "preamp": 31},
	} {
		if request(t, a, "POST", "/api/remote", body).Code != 400 {
			t.Fatal("invalid gain accepted")
		}
	}
	res := request(t, a, "GET", "/api/remote", nil)
	var status struct {
		ReplayGain struct {
			Gain    string
			Preamp  float64
			Protect bool
		}
		AudioParameters struct{ Gain string }
	}
	if err := json.Unmarshal(res.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.ReplayGain.Gain != "track" || status.ReplayGain.Preamp != 2 || status.AudioParameters.Gain != "track" {
		t.Fatal(res.Body.String())
	}
}

func TestServerGainUpdatePreservesActiveRound(t *testing.T) {
	a, sessions := remoteFixture(t)
	remoteOK(t, a, map[string]any{"action": "shuffle", "shuffle": true})
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b"}, "gainContext": "album"})
	awaitSession(t, sessions)
	a.remote.mu.Lock()
	session := a.remote.saved.PlaybackSession
	a.remote.mu.Unlock()
	remoteOK(t, a, map[string]any{"action": "gain", "gain": "auto", "preamp": -2, "protect": true})
	awaitSession(t, sessions)
	a.remote.mu.Lock()
	defer a.remote.mu.Unlock()
	if a.remote.saved.PlaybackSession != session || !a.remote.saved.Shuffle || len(a.remote.saved.ShuffleVisited) != 1 || a.remote.saved.ShuffleVisited[0] != "a" || remoteGainMode(a.remote.saved) != "album" {
		t.Fatal("gain update reset active round")
	}
}

func TestRemoteFailurePolicySkipsMissingTrackAndPersists(t *testing.T) {
	a, sessions := remoteFixture(t)
	remoteOK(t, a, map[string]any{"action": "failure", "failure": "skip"})
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b"}, "playing": false})
	if err := a.store.Update(func(st *State) error { st.Tracks[0].Path = "missing.wav"; return nil }); err != nil {
		t.Fatal(err)
	}
	remoteOK(t, a, map[string]any{"action": "play"})
	awaitSession(t, sessions)
	a.remote.mu.Lock()
	index := a.remote.saved.Index
	a.remote.mu.Unlock()
	if index != 1 {
		t.Fatal("did not skip missing track")
	}
	remoteOK(t, a, map[string]any{"action": "pause"})
	restored, err := NewRemote(a)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if restored.saved.Failure != "skip" {
		t.Fatal("failure policy not saved")
	}
	if request(t, a, "POST", "/api/remote", map[string]any{"action": "failure", "failure": "bad"}).Code != 400 {
		t.Fatal("invalid policy accepted")
	}
}

func TestRemoteSkipAllFailedIsBounded(t *testing.T) {
	for _, shuffle := range []bool{false, true} {
		for _, repeat := range []string{"off", "single", "all"} {
			r := &Remote{saved: RemoteSaved{Queue: []string{"a", "b", "a", "c"}, Failure: "skip", Repeat: repeat, Shuffle: shuffle}}
			r.resetShuffleLocked()
			attempts := 0
			for {
				attempts++
				if !r.skipFailed(remoteTrackError{errors.New("decode failed")}) {
					break
				}
				if attempts > 3 {
					t.Fatal("retried failed tracks forever")
				}
			}
			if attempts != 3 || r.state != "stop" {
				t.Fatalf("shuffle=%v repeat=%s attempts=%d state=%s", shuffle, repeat, attempts, r.state)
			}
		}
	}
	r := &Remote{saved: RemoteSaved{Queue: []string{"a", "b"}, Failure: "stop"}}
	if r.skipFailed(remoteTrackError{errors.New("failed")}) || r.saved.Index != 0 {
		t.Fatal("stop policy skipped")
	}
}

func TestRemoteSkipAllMissingSourcesStops(t *testing.T) {
	a, _ := remoteFixture(t)
	remoteOK(t, a, map[string]any{"action": "failure", "failure": "skip"})
	remoteOK(t, a, map[string]any{"action": "repeat", "repeat": "all"})
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b", "c"}, "playing": false})
	if err := a.store.Update(func(st *State) error {
		for i := range st.Tracks {
			st.Tracks[i].Path = "missing.wav"
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	res := request(t, a, "POST", "/api/remote", map[string]any{"action": "play"})
	if res.Code != 400 {
		t.Fatal(res.Body.String())
	}
	a.remote.mu.Lock()
	defer a.remote.mu.Unlock()
	if len(a.remote.failed) != 3 || a.remote.state != "stop" {
		t.Fatal("all-failed playback did not stop")
	}
}

func TestRemoteSkipDoesNotRetryReceiverErrors(t *testing.T) {
	r := &Remote{saved: RemoteSaved{Queue: []string{"a", "b"}, Failure: "skip", Repeat: "all"}}
	if r.skipFailed(errors.New("receiver disconnected")) || r.saved.Index != 0 {
		t.Fatal("receiver failure must not consume queue")
	}
}

func TestRemoteStartSkipsStaleSource(t *testing.T) {
	a, sessions := remoteFixture(t)
	remoteOK(t, a, map[string]any{"action": "failure", "failure": "skip"})
	if err := a.store.Update(func(st *State) error { st.Tracks[0].Path = "missing.wav"; return nil }); err != nil {
		t.Fatal(err)
	}
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b"}})
	awaitSession(t, sessions)
	a.remote.mu.Lock()
	index := a.remote.saved.Index
	a.remote.mu.Unlock()
	if index != 1 {
		t.Fatal("start did not skip stale source")
	}
}

func TestRemoteDecodeFailureSkipsToNextTrack(t *testing.T) {
	a, sessions := remoteFixture(t)
	root := a.store.Read().Sources[0].Path
	if err := os.WriteFile(filepath.Join(root, "broken.wav"), []byte("invalid audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.store.Update(func(st *State) error { st.Tracks[0].Path = "broken.wav"; return nil }); err != nil {
		t.Fatal(err)
	}
	remoteOK(t, a, map[string]any{"action": "failure", "failure": "skip"})
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b"}})
	// The speculative connection for the invalid source is closed without audio.
	bad := <-sessions
	select {
	case <-bad.done:
	case <-time.After(3 * time.Second):
		t.Fatal("failed track retained its receiver")
	}
	select {
	case <-bad.started:
		t.Fatal("invalid source streamed audio")
	default:
	}
	good := awaitSession(t, sessions)
	if good.metadata.ID != "b" {
		t.Fatalf("connected for invalid source: %s", good.metadata.ID)
	}
	a.remote.mu.Lock()
	defer a.remote.mu.Unlock()
	if a.remote.saved.Index != 1 {
		t.Fatal("decode failure was not skipped")
	}
}

func TestRemoteRetriesUnstartedSessionOnce(t *testing.T) {
	for _, recover := range []bool{true, false} {
		t.Run(fmt.Sprint(recover), func(t *testing.T) {
			a, sessions := remoteFixture(t)
			calls := 0
			a.remote.connect = func(context.Context, airplay.Device, string, *airplay.Credentials) (remoteSession, error) {
				calls++
				s := &testAirplaySession{done: make(chan struct{}), finish: make(chan struct{}), started: make(chan struct{})}
				if calls == 1 || !recover {
					s.streamError = airplay.ErrSessionNotStarted
				}
				sessions <- s
				return s, nil
			}
			remoteOK(t, a, map[string]any{"action": "gain", "gain": "track", "preamp": -3, "protect": true})
			remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b"}, "index": 0})
			first := <-sessions
			select {
			case <-first.done:
			case <-time.After(3 * time.Second):
				t.Fatal("failed session not closed")
			}
			if recover {
				awaitSession(t, sessions)
				remoteWait(t, a.remote, func() bool { return a.remote.state == "play" && a.remote.saved.Index == 0 })
			} else {
				remoteWait(t, a.remote, func() bool { return a.remote.lastError != "" && a.remote.state != "loading" })
			}
			a.remote.Close()
			if calls != 2 {
				t.Fatalf("got %d connection attempts", calls)
			}
		})
	}
}

// Report the first audio separately, before draining the rest of the source.
type recordingAirplaySession struct {
	*testAirplaySession
	first chan struct{}
	pcm   bytes.Buffer
}

func (s *recordingAirplaySession) Stream(ctx context.Context, reader io.Reader, progress func(time.Duration)) error {
	if _, err := io.CopyN(&s.pcm, reader, airplay.PCMBytes); err != nil {
		return err
	}
	close(s.first)
	return s.testAirplaySession.Stream(ctx, io.TeeReader(reader, &s.pcm), progress)
}

func TestRemoteStreamsCacheMissDuringConversionAndConnectsInParallel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell decoder fixture")
	}
	a, _ := remoteFixture(t)
	dir := t.TempDir()
	t.Setenv("HARMONIA_TEST_STREAM_DIR", dir)
	want := bytes.Repeat([]byte{4, 3, 2, 1}, 12000)
	if err := os.WriteFile(filepath.Join(dir, "source.wav"), testPCMBytes(want), 0600); err != nil {
		t.Fatal(err)
	}
	decoder := filepath.Join(dir, "decoder")
	// Neither branch can finish by itself. The decoder waits for the dial,
	// then waits again for the test to observe the first packet of PCM.
	script := `#!/bin/sh
set -eu
for arg do output=$arg; done
cd "$HARMONIA_TEST_STREAM_DIR"
touch decoding
while [ ! -f connected ]; do sleep 0.01; done
dd if=source.wav of="$output" bs=1024 count=32 2>/dev/null
while [ ! -f finish ]; do sleep 0.01; done
dd if=source.wav bs=1024 skip=32 2>/dev/null >> "$output"
`
	if err := os.WriteFile(decoder, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	a.cache.ffmpeg = decoder
	session := &recordingAirplaySession{first: make(chan struct{}), testAirplaySession: &testAirplaySession{done: make(chan struct{}), finish: make(chan struct{}), started: make(chan struct{})}}
	a.remote.connect = func(ctx context.Context, _ airplay.Device, _ string, _ *airplay.Credentials) (remoteSession, error) {
		for {
			if _, err := os.Stat(filepath.Join(dir, "decoding")); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Millisecond):
			}
		}
		return session, os.WriteFile(filepath.Join(dir, "connected"), nil, 0600)
	}
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a"}})
	select {
	case <-session.first:
	case <-time.After(3 * time.Second):
		t.Fatal("no audio while the decoder and handshake overlapped")
	}
	if err := os.WriteFile(filepath.Join(dir, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.started:
	case <-time.After(3 * time.Second):
		t.Fatal("did not drain decoder")
	}
	if !bytes.Equal(session.pcm.Bytes(), want) {
		t.Fatalf("streamed %d incorrect PCM bytes", session.pcm.Len())
	}
	remoteOK(t, a, map[string]any{"action": "pause"})
	a.cache.ffmpeg = filepath.Join(dir, "missing")
	track, source, _ := trackFromState(a.store.Read(), "a")
	pcm, release, err := a.remotePCM(context.Background(), track, source, RemoteSaved{Position: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	data, err := io.ReadAll(pcm)
	if err != nil || !bytes.Equal(data, want[4410*4:]) {
		t.Fatal("finalized cache seek did not match streamed samples", err)
	}
}

func TestRemoteDecoderFailureCancelsPendingConnection(t *testing.T) {
	a, _ := remoteFixture(t)
	a.cache.ffmpeg = filepath.Join(t.TempDir(), "missing-decoder")
	cancelled := make(chan struct{})
	a.remote.connect = func(ctx context.Context, _ airplay.Device, _ string, _ *airplay.Credentials) (remoteSession, error) {
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a"}, "index": 0})
	remoteWait(t, a.remote, func() bool { return strings.Contains(a.remote.lastError, "conversion failed") })
	select {
	case <-cancelled:
	default:
		t.Fatal("decoder failure leaked a pending connection")
	}
}

// Seek/history tests must contain real PCM beyond their simulated playhead.
func extendRemoteAudio(t *testing.T, a *App) {
	t.Helper()
	root := a.store.Read().Sources[0].Path
	output := filepath.Join(root, "long.wav")
	if b, err := exec.Command("ffmpeg", "-v", "error", "-stream_loop", "-1", "-i", filepath.Join(root, "track.wav"), "-t", "60", output).CombinedOutput(); err != nil {
		t.Fatalf("extend fixture: %v: %s", err, b)
	}
	if err := os.Rename(output, filepath.Join(root, "track.wav")); err != nil {
		t.Fatal(err)
	}
}

func testPCMBytes(pcm []byte) []byte {
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+len(pcm)))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(2), uint32(44100), uint32(176400), uint16(4), uint16(16)} {
		binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}

type pauseTestSession struct {
	*testAirplaySession
	flushErr, resumeErr error
	segments            chan time.Duration
}

func (s *pauseTestSession) Flush() error  { return s.flushErr }
func (s *pauseTestSession) Resume() error { return s.resumeErr }
func (s *pauseTestSession) Stream(ctx context.Context, _ io.Reader, progress func(time.Duration)) error {
	progress(250 * time.Millisecond)
	s.segments <- s.metadata.Position
	<-ctx.Done()
	return ctx.Err()
}

func TestRemoteWarmPauseAndReplay(t *testing.T) {
	for _, scenario := range []string{"resume", "replay", "flush-rejected", "resume-failed", "next-flush-rejected", "next-resume-failed", "expired", "output-released"} {
		t.Run(scenario, func(t *testing.T) {
			a, _ := remoteFixture(t)
			r := a.remote
			sessions := make(chan *pauseTestSession, 3)
			r.connect = func(context.Context, airplay.Device, string, *airplay.Credentials) (remoteSession, error) {
				s := &pauseTestSession{testAirplaySession: &testAirplaySession{done: make(chan struct{})}, segments: make(chan time.Duration, 3)}
				if scenario == "flush-rejected" || scenario == "next-flush-rejected" {
					s.flushErr = errors.New("unsupported FLUSH")
				}
				if scenario == "resume-failed" || scenario == "next-resume-failed" {
					s.resumeErr = errors.New("receiver disconnected")
				}
				sessions <- s
				return s, nil
			}
			nextSession := func() *pauseTestSession {
				t.Helper()
				select {
				case s := <-sessions:
					return s
				case <-time.After(3 * time.Second):
					t.Fatal("missing connection")
					return nil
				}
			}
			checkPosition := func(s *pauseTestSession, want time.Duration) {
				t.Helper()
				select {
				case pos := <-s.segments:
					if pos != want {
						t.Fatalf("stream started at %v, want %v", pos, want)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("no audio on expected connection")
				}
			}
			remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b"}})
			first := nextSession()
			checkPosition(first, 0)
			if strings.HasPrefix(scenario, "next-") {
				remoteOK(t, a, map[string]any{"action": "next"})
				second := nextSession()
				checkPosition(second, 0)
				if second.metadata.ID != "b" {
					t.Fatalf("fallback started %s instead of selected track", second.metadata.ID)
				}
				select {
				case <-first.done:
				default:
					t.Fatal("failed connection was not released")
				}
				return
			}
			if scenario == "replay" {
				remoteOK(t, a, map[string]any{"action": "seek", "position": 0})
				checkPosition(first, 0)
				return
			}
			remoteOK(t, a, map[string]any{"action": "pause"})
			remoteWait(t, r, func() bool { return r.state == "pause" && r.saved.Position == 250 })
			if scenario == "expired" {
				r.mu.Lock()
				r.holdUntil = time.Now().Add(-time.Second)
				r.mu.Unlock()
			} else if scenario == "output-released" {
				remoteOK(t, a, map[string]any{"action": "outputs", "outputs": []string{}})
			}
			if scenario == "expired" || scenario == "output-released" || scenario == "flush-rejected" {
				select {
				case <-first.done:
				case <-time.After(time.Second):
					t.Fatal("receiver not released")
				}
			}
			if scenario == "output-released" {
				return
			}
			remoteOK(t, a, map[string]any{"action": "play"})
			if scenario == "resume" {
				checkPosition(first, 250*time.Millisecond)
				select {
				case <-first.done:
					t.Fatal("reused a closed session")
				default:
				}
			} else {
				checkPosition(nextSession(), 250*time.Millisecond)
				select {
				case <-first.done:
				default:
					t.Fatal("old session leaked")
				}
			}
		})
	}
}

func TestRemoteManualTrackChangesKeepSessionAcrossCancelledPreparation(t *testing.T) {
	a, _ := remoteFixture(t)
	r := a.remote
	connected := make(chan *pauseTestSession, 5)
	r.connect = func(context.Context, airplay.Device, string, *airplay.Credentials) (remoteSession, error) {
		s := &pauseTestSession{testAirplaySession: &testAirplaySession{done: make(chan struct{})}, segments: make(chan time.Duration, 4)}
		connected <- s
		return s, nil
	}
	preparing := make(chan struct{})
	cancelled := make(chan struct{})
	var firstB sync.Once
	r.openPCM = func(ctx context.Context, track Track, _ string, _ RemoteSaved) (io.Reader, func(), error) {
		if track.ID == "b" {
			firstB.Do(func() {
				close(preparing)
				<-ctx.Done()
				close(cancelled)
			})
		}
		// Even a decoder that returns data just after cancellation must not
		// gain ownership of the held session or publish track B's metadata.
		return bytes.NewReader(make([]byte, 64)), func() {}, nil
	}
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a", "b", "c"}})
	var first *pauseTestSession
	select {
	case first = <-connected:
	case <-time.After(time.Second):
		t.Fatal("first track did not connect")
	}
	check := func(id string) {
		t.Helper()
		select {
		case position := <-first.segments:
			if first.metadata.ID != id || position != 0 {
				t.Fatalf("playing %v at %v, want %v at zero", first.metadata.ID, position, id)
			}
		case <-time.After(time.Second):
			t.Fatalf("no %s on the original session", id)
		}
	}
	check("a")
	remoteOK(t, a, map[string]any{"action": "next"})
	select {
	case <-preparing:
	case <-time.After(time.Second):
		t.Fatal("second track did not enter preparation")
	}
	remoteOK(t, a, map[string]any{"action": "next"})
	check("c")
	select {
	case <-cancelled:
	default:
		t.Fatal("intermediate decoder was not cancelled")
	}
	remoteOK(t, a, map[string]any{"action": "previous"})
	check("b")
	remoteOK(t, a, map[string]any{"action": "select", "index": 0})
	check("a")
	remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"b", "c"}, "index": 1, "gainContext": "album"})
	check("c")
	select {
	case <-connected:
		t.Fatal("manual track change reconnected")
	default:
	}
}

func TestAirPlayPlaybackTraceOptIn(t *testing.T) {
	for _, setting := range []string{"", "true"} {
		t.Run("setting="+setting, func(t *testing.T) {
			t.Setenv("HARMONIA_AIRPLAY_TRACE", setting)
			a, sessions := remoteFixture(t)
			a.config.AirPlayTrace = ConfigFromEnv().AirPlayTrace
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			remoteOK(t, a, map[string]any{"action": "start", "ids": []string{"a"}})
			awaitSession(t, sessions)
			a.remote.Close()
			for _, field := range []string{"AirPlay trace", "stage=connect", "stage=pcm_source", "stage=pcm_ready", "stage=metadata", "duration_ms=", "elapsed_ms="} {
				if strings.Contains(logs.String(), field) != (setting == "true") {
					t.Fatalf("setting=%q field=%s logs=%s", setting, field, logs.String())
				}
			}
		})
	}
}
