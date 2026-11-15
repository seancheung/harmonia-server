package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const waveformPoints = 512
const waveformVersion byte = 1

var waveformName = regexp.MustCompile("^[0-9a-f]{64}$")

func waveformFilename(id, revision string) string { return id + revision }

func validWaveform(data []byte) bool {
	if len(data) != 1+waveformPoints*2 || data[0] != waveformVersion {
		return false
	}
	for i := 1; i < len(data); i += 2 {
		if binary.LittleEndian.Uint16(data[i:]) > 1000 {
			return false
		}
	}
	return true
}

// Enumerate bounded batches and query only IDs represented by cache files.
func (a *App) cleanWaveforms(ctx context.Context) {
	if ctx.Err() != nil || len(a.scanner.Status().Errors) != 0 {
		return
	}
	var failed bool
	if err := a.store.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sources WHERE active=1 AND error <> '')").Scan(&failed); err != nil {
		if ctx.Err() == nil {
			a.scanner.problem(err)
		}
		return
	}
	if failed {
		return
	}
	dir := filepath.Join(a.config.CacheDir, "waveforms")
	handle, err := os.Open(dir)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		a.scanner.problem(err)
		return
	}
	defer handle.Close()
	for {
		files, err := handle.ReadDir(200)
		if err != nil && err != io.EOF {
			a.scanner.problem(err)
			return
		}
		if len(files) == 0 {
			return
		}
		// Serialize each batch with generation, including temporary file cleanup.
		select {
		case a.waveformSlot <- struct{}{}:
		case <-ctx.Done():
			return
		}
		cleanErr := a.cleanWaveformBatch(ctx, dir, files)
		<-a.waveformSlot
		if cleanErr != nil {
			if ctx.Err() == nil {
				a.scanner.problem(cleanErr)
			}
			return
		}
		if ctx.Err() != nil || len(a.scanner.Status().Errors) != 0 {
			return
		}
	}
}

func (a *App) cleanWaveformBatch(ctx context.Context, dir string, files []os.DirEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(a.scanner.Status().Errors) != 0 {
		return nil
	}
	ids := []any{}
	for _, file := range files {
		if !file.IsDir() && waveformName.MatchString(file.Name()) {
			ids = append(ids, file.Name()[:32])
		}
	}
	valid := map[string]bool{}
	if len(ids) > 0 {
		rows, err := a.store.db.QueryContext(ctx, "SELECT id, revision FROM tracks WHERE missing=0 AND duration>0 AND id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+")", ids...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, revision string
			if err := rows.Scan(&id, &revision); err != nil {
				rows.Close()
				return err
			}
			valid[waveformFilename(id, revision)] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(a.scanner.Status().Errors) != 0 {
			return nil
		}
		if file.IsDir() || valid[file.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(dir, file.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Reduce PCM incrementally so generating a waveform never retains decoded audio.
type waveformPCM struct {
	peaks      [waveformPoints]int
	samples    int64
	total      float64
	pending    byte
	hasPending bool
}

func (p *waveformPCM) Write(b []byte) (int, error) {
	n := len(b)
	add := func(lo, hi byte) {
		v := int(int16(binary.LittleEndian.Uint16([]byte{lo, hi})))
		if v < 0 {
			v = -v
		}
		index := min(waveformPoints-1, int(float64(p.samples)*waveformPoints/p.total))
		p.peaks[index] = max(p.peaks[index], v)
		p.samples++
	}
	if p.hasPending && len(b) > 0 {
		add(p.pending, b[0])
		b = b[1:]
		p.hasPending = false
	}
	for len(b) >= 2 {
		add(b[0], b[1])
		b = b[2:]
	}
	if len(b) > 0 {
		p.pending = b[0]
		p.hasPending = true
	}
	return n, nil
}

func (a *App) waveform(w http.ResponseWriter, r *http.Request) {
	t, path, err := a.track(r.PathValue("id"))
	if err != nil || t.Duration <= 0 || math.IsNaN(t.Duration) || math.IsInf(t.Duration, 0) {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	revision := t.Revision
	cachePath := filepath.Join(a.config.CacheDir, "waveforms", waveformFilename(t.ID, revision))
	serve := func(data []byte) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "private, no-cache")
		w.Header().Set("ETag", fmt.Sprintf("\"waveform-%d-%s\"", waveformVersion, revision))
		http.ServeContent(w, r, "waveform", info.ModTime(), bytes.NewReader(data))
	}
	cached := func() bool {
		data, e := os.ReadFile(cachePath)
		if e == nil && validWaveform(data) {
			serve(data)
			return true
		}
		return false
	}
	if cached() {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	select {
	case a.waveformSlot <- struct{}{}:
		defer func() { <-a.waveformSlot }()
	case <-ctx.Done():
		http.Error(w, "waveform unavailable", http.StatusServiceUnavailable)
		return
	}
	if cached() {
		return
	}
	pcm := &waveformPCM{total: t.Duration * 8000}
	cmd := exec.CommandContext(ctx, a.config.FFmpeg, "-nostdin", "-v", "error", "-threads", "1", "-i", path, "-map", "0:a:0", "-vn", "-ac", "1", "-ar", "8000", "-f", "s16le", "pipe:1")
	cmd.Stdout = pcm
	if err = cmd.Run(); err != nil || pcm.samples == 0 {
		http.Error(w, "waveform unavailable", http.StatusServiceUnavailable)
		return
	}
	peaks := make([]int, waveformPoints)
	maximum := 0
	for _, v := range pcm.peaks {
		maximum = max(maximum, v)
	}
	if maximum > 0 {
		for i, v := range pcm.peaks {
			peaks[i] = int(math.Sqrt(float64(v)/float64(maximum)) * 1000)
		}
	}
	data := make([]byte, 1+waveformPoints*2)
	data[0] = waveformVersion
	for i, peak := range peaks {
		binary.LittleEndian.PutUint16(data[1+i*2:], uint16(peak))
	}
	if os.MkdirAll(filepath.Dir(cachePath), 0755) == nil {
		if os.WriteFile(cachePath+".tmp", data, 0644) == nil {
			_ = os.Rename(cachePath+".tmp", cachePath)
		}
	}
	serve(data)
}
