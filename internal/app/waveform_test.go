package app

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWaveformCleanup(t *testing.T) {
	for _, scenario := range []string{"success", "scan error", "source error", "cancelled", "cancelled waiting"} {
		t.Run(scenario, func(t *testing.T) {
			a := testApp(t)
			id, revision, missing := newID(), newID(), newID()
			if err := a.store.Update(func(st *State) error {
				st.Sources = []Source{{ID: "source", Path: t.TempDir()}}
				if scenario == "source error" {
					st.Sources[0].Error = "offline"
				}
				// The audio path deliberately does not exist: cleanup must not stat audio.
				st.Tracks = []Track{{ID: id, SourceID: "source", Path: "absent.wav", Revision: revision, Duration: 1}, {ID: missing, SourceID: "source", Revision: revision, Duration: 1, Missing: true}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(a.config.CacheDir, "waveforms")
			names := []string{id + revision, id + newID(), missing + revision, newID() + revision, "old.json", "invalid", id + revision + ".tmp"}
			// More than one batch, including malformed and legacy names.
			for i := 0; i < 410; i++ {
				names = append(names, fmt.Sprintf("legacy-%d.json", i))
			}
			for _, name := range names {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("not read during cleanup"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch scenario {
			case "scan error":
				a.scanner.problem(fmt.Errorf("failed"))
			case "cancelled":
				cancel()
			case "cancelled waiting":
				a.waveformSlot <- struct{}{}
				defer func() { <-a.waveformSlot }()
				go cancel()
			}
			a.scanner.cleanWaveforms(ctx)
			files, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			want := len(names)
			if scenario == "success" {
				want = 1
			}
			if len(files) != want {
				t.Fatalf("got %d want %d", len(files), want)
			}
			if _, err := os.Stat(filepath.Join(dir, id+revision)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWaveformBinaryValidation(t *testing.T) {
	data := make([]byte, 1025)
	data[0] = waveformVersion
	binary.LittleEndian.PutUint16(data[1:], 1000)
	if !validWaveform(data) || validWaveform(data[:1023]) || validWaveform(append(data, 0)) {
		t.Fatal("length validation")
	}
	binary.LittleEndian.PutUint16(data[1:], 1001)
	if validWaveform(data) {
		t.Fatal("range validation")
	}
	binary.LittleEndian.PutUint16(data[1:], 1000)
	data[0] = waveformVersion + 1
	if validWaveform(data) {
		t.Fatal("unknown version accepted")
	}
	for _, name := range []string{newID() + newID()} {
		if !waveformName.MatchString(name) {
			t.Fatal("valid name rejected")
		}
	}
	for _, name := range []string{"old.json", newID(), newID() + newID() + ".tmp", strings.Repeat("G", 64)} {
		if waveformName.MatchString(name) {
			t.Fatal("invalid name accepted")
		}
	}
}

func TestWaveformPCMChunkBoundaries(t *testing.T) {
	pcm := &waveformPCM{total: 1024}
	data := make([]byte, 2048)
	for i := 0; i < 1024; i++ {
		value := int16(100)
		if i == 0 {
			value = -32768
		}
		if i == 1023 {
			value = 30000
		}
		binary.LittleEndian.PutUint16(data[i*2:], uint16(value))
	}
	for len(data) > 0 {
		n := min(7, len(data))
		if written, err := pcm.Write(data[:n]); err != nil || written != n {
			t.Fatal(written, err)
		}
		data = data[n:]
	}
	if pcm.samples != 1024 || pcm.hasPending || pcm.peaks[0] != 32768 || pcm.peaks[511] != 30000 || pcm.peaks[256] != 100 {
		t.Fatalf("unexpected aggregation: %#v", pcm)
	}
}

func TestWaveformEndpointCache(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	a := testApp(t)
	trackID, revision := newID(), newID()
	root := t.TempDir()
	const samples = 8000
	wav := make([]byte, 44+samples*2)
	copy(wav, "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], 8000)
	binary.LittleEndian.PutUint32(wav[28:], 16000)
	binary.LittleEndian.PutUint16(wav[32:], 2)
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], samples*2)
	for i := 0; i < samples; i++ {
		binary.LittleEndian.PutUint16(wav[44+i*2:], uint16(int16(math.Sin(float64(i)*2*math.Pi*440/8000)*12000)))
	}
	if err := os.WriteFile(filepath.Join(root, "test.wav"), wav, 0644); err != nil {
		t.Fatal(err)
	}
	if err := a.store.Update(func(st *State) error {
		st.Sources = []Source{{ID: "source", Name: "Music", Path: root}}
		st.Tracks = []Track{{ID: trackID, SourceID: "source", Path: "test.wav", Duration: 1, Revision: revision}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	first := request(t, a, http.MethodGet, "/api/tracks/"+trackID+"/waveform", nil)
	if first.Code != 200 {
		t.Fatalf("generate: %d %s", first.Code, first.Body.String())
	}
	files, err := os.ReadDir(filepath.Join(a.config.CacheDir, "waveforms"))
	if err != nil || len(files) != 1 {
		t.Fatalf("waveform not written to cache root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.config.DataDir, "waveforms")); !os.IsNotExist(err) {
		t.Fatal("waveform written under persistent data")
	}
	if first.Header().Get("Content-Type") != "application/octet-stream" || !validWaveform(first.Body.Bytes()) || binary.LittleEndian.Uint16(first.Body.Bytes()[1:]) == 0 {
		t.Fatal("invalid binary response")
	}
	if files[0].Name() != trackID+revision {
		t.Fatal("incorrect cache name")
	}
	disk, err := os.ReadFile(filepath.Join(a.config.CacheDir, "waveforms", files[0].Name()))
	if err != nil || string(disk) != first.Body.String() {
		t.Fatal("cache differs from response")
	}
	disk[0] = waveformVersion + 1
	if err := os.WriteFile(filepath.Join(a.config.CacheDir, "waveforms", files[0].Name()), disk, 0644); err != nil {
		t.Fatal(err)
	}
	regenerated := request(t, a, http.MethodGet, "/api/tracks/"+trackID+"/waveform", nil)
	if regenerated.Code != 200 || regenerated.Body.String() != first.Body.String() {
		t.Fatal("unsupported cached version was not regenerated")
	}

	a.config.FFmpeg = filepath.Join(root, "missing-ffmpeg")
	cached := request(t, a, http.MethodGet, "/api/tracks/"+trackID+"/waveform", nil)
	if cached.Code != 200 || cached.Body.String() != first.Body.String() {
		t.Fatal("cache did not avoid decoding")
	}
	if err := a.store.Update(func(st *State) error { st.Tracks[0].Revision = newID(); return nil }); err != nil {
		t.Fatal(err)
	}
	stale := request(t, a, http.MethodGet, "/api/tracks/"+trackID+"/waveform", nil)
	if stale.Code != http.StatusServiceUnavailable {
		t.Fatalf("stale waveform reused: %d", stale.Code)
	}
}

func TestWaveformPCMSilenceAndOverrun(t *testing.T) {
	pcm := &waveformPCM{total: 2}
	_, _ = pcm.Write([]byte{0, 0, 0, 0, 1, 0})
	if pcm.peaks[0] != 0 || pcm.peaks[511] != 1 {
		t.Fatal(pcm.peaks)
	}
}
