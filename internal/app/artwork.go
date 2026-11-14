package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
)

type ArtworkAsset struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	MIME string `json:"mime"`
	Size int64  `json:"size"`
}
type ArtworkSource struct {
	ID          string `json:"id"`
	Path        string `json:"path"`
	Fingerprint string `json:"fingerprint"`
	ArtworkID   string `json:"artworkId"`
}

func (a *App) cachedArtworkPath(revision string) string {
	if revision == "" {
		return ""
	}
	return filepath.Join(a.config.CacheDir, "artwork", revision+".image")
}

func trackArtwork(t Track) *Artwork {
	if t.Missing || t.ArtworkRevision == "" {
		return nil
	}
	return &Artwork{URL: "/api/artwork/" + t.ArtworkRevision, Revision: t.ArtworkRevision}
}
func albumArtwork(tracks []Track, id string) *Artwork {
	var first *Track
	for _, t := range tracks {
		if t.Missing || t.AlbumID != id {
			continue
		}
		if first == nil || artworkTrackLess(t, *first) {
			copy := t
			first = &copy
		}
	}
	if first == nil {
		return nil
	}
	return trackArtwork(*first)
}

// Build collection artwork in one pass over persisted track metadata.
func catalogArtwork(st State) (map[string]*Artwork, map[string]*Artwork) {
	first := map[string]Track{}
	for _, t := range st.Tracks {
		if t.Missing || t.AlbumID == "" {
			continue
		}
		old, ok := first[t.AlbumID]
		if !ok || artworkTrackLess(t, old) {
			first[t.AlbumID] = t
		}
	}
	albums := map[string]*Artwork{}
	for id, t := range first {
		albums[id] = trackArtwork(t)
	}
	artists := map[string]*Artwork{}
	chosen := map[string]string{}
	for _, t := range st.Tracks {
		if t.Missing || albums[t.AlbumID] == nil {
			continue
		}
		names := append(members(t.Artist, st.TagSeparators), members(t.AlbumArtist, st.TagSeparators)...)
		if len(names) == 0 {
			names = []string{"__unknown__"}
		}
		for _, name := range names {
			key := nameKey(name)
			if old, ok := chosen[key]; !ok || t.AlbumID < old {
				chosen[key] = t.AlbumID
				artists[key] = albums[t.AlbumID]
			}
		}
	}
	return albums, artists
}

func (s *Scanner) refreshCovers(ctx context.Context) {
	if ctx.Err() != nil || len(s.Status().Errors) != 0 {
		return
	}
	st := s.store.Read()
	roots := map[string]string{}
	for _, src := range st.Sources {
		if src.Error != "" {
			return
		}
		roots[src.ID] = src.Path
	}
	assets := map[string]ArtworkAsset{}
	previous := map[string]ArtworkSource{}
	for _, asset := range st.ArtworkAssets {
		asset.Path = filepath.Join(s.artDir, asset.ID+".image")
		assets[asset.ID] = asset
	}
	for _, source := range st.ArtworkSources {
		previous[source.ID] = source
	}
	resolved := map[string]ArtworkSource{}
	directories := map[string]string{}
	assignments := map[string]string{}
	resolve := func(path, kind string) (string, error) {
		canonical, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		canonical, err = filepath.Abs(canonical)
		if err != nil {
			return "", err
		}
		info, err := os.Stat(canonical)
		if err != nil {
			return "", err
		}
		id := entityID("artwork-source", kind+":"+canonical)
		fingerprint := fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
		if source, ok := resolved[id]; ok {
			return source.ArtworkID, nil
		}
		if source, ok := previous[id]; ok && source.Fingerprint == fingerprint {
			if source.ArtworkID == "" {
				resolved[id] = source
				return "", nil
			}
			if asset, ok := assets[source.ArtworkID]; ok {
				if cached, err := os.Stat(asset.Path); err == nil && cached.Size() == asset.Size {
					resolved[id] = source
					return source.ArtworkID, nil
				}
			}
		}
		source := ArtworkSource{ID: id, Path: canonical, Fingerprint: fingerprint}
		input := canonical
		if kind == "embedded" {
			if _, err := exec.LookPath(s.ffmpeg); err != nil {
				return "", err
			}
			temp, err := os.CreateTemp(s.artDir, ".extract-*")
			if err != nil {
				return "", err
			}
			input = temp.Name()
			temp.Close()
			defer os.Remove(input)
			if !s.extractArtwork(ctx, canonical, input) {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				resolved[id] = source // Persist negative results, too.
				return "", nil
			}
		}
		data, err := os.ReadFile(input)
		if err != nil {
			return "", err
		}
		hash := sha256.Sum256(data)
		source.ArtworkID = hex.EncodeToString(hash[:])
		path = filepath.Join(s.artDir, source.ArtworkID+".image")
		if _, ok := assets[source.ArtworkID]; !ok || !validArtwork(path) {
			temp, err := os.CreateTemp(s.artDir, ".write-*")
			if err != nil {
				return "", err
			}
			tempPath := temp.Name()
			defer os.Remove(tempPath)
			_, writeErr := temp.Write(data)
			closeErr := temp.Close()
			if writeErr != nil {
				return "", writeErr
			}
			if closeErr != nil {
				return "", closeErr
			}
			if err = os.Rename(tempPath, path); err != nil {
				return "", err
			}
		}
		assets[source.ArtworkID] = ArtworkAsset{ID: source.ArtworkID, Path: path, MIME: http.DetectContentType(data), Size: int64(len(data))}
		resolved[id] = source
		return source.ArtworkID, nil
	}
	for _, track := range st.Tracks {
		if ctx.Err() != nil {
			return
		}
		if track.Missing {
			continue
		}
		root, ok := roots[track.SourceID]
		if !ok {
			continue
		}
		dir := filepath.Join(root, filepath.FromSlash(track.Folder))
		if discDirectory.MatchString(filepath.Base(dir)) {
			dir = filepath.Dir(dir)
		}
		cover, checked := directories[dir]
		if !checked {
			for _, name := range []string{"cover", "folder", "front"} {
				for _, ext := range []string{"jpg", "jpeg", "png"} {
					path := filepath.Join(dir, name+"."+ext)
					if cover == "" && validArtwork(path) {
						cover = path
					}
				}
			}
			directories[dir] = cover
		}
		input, kind := cover, "image"
		if input == "" {
			input = filepath.Join(root, filepath.FromSlash(track.Path))
			kind = "embedded"
		}
		id, err := resolve(input, kind)
		if err != nil {
			if ctx.Err() == nil {
				s.problem(err)
			}
			return
		}
		assignments[track.ID] = id
	}
	keep := map[string]bool{}
	err := s.store.Update(func(current *State) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		for i := range current.Tracks {
			t := &current.Tracks[i]
			id, ok := assignments[t.ID]
			if t.Missing {
				id = ""
				ok = true
			}
			if !ok {
				continue
			}
			t.ArtworkRevision = id
			t.Cover = assets[id].Path
			t.HasCover = id != ""
		}
		used := map[string]bool{}
		for _, t := range current.Tracks {
			if !t.Missing && t.ArtworkRevision != "" {
				used[t.ArtworkRevision] = true
			}
		}
		current.ArtworkAssets = nil
		for id, asset := range assets {
			if used[id] {
				current.ArtworkAssets = append(current.ArtworkAssets, asset)
				keep[filepath.Base(asset.Path)] = true
			}
		}
		current.ArtworkSources = nil
		for _, source := range resolved {
			if source.ArtworkID == "" || used[source.ArtworkID] {
				current.ArtworkSources = append(current.ArtworkSources, source)
			}
		}
		sort.Slice(current.ArtworkAssets, func(i, j int) bool { return current.ArtworkAssets[i].ID < current.ArtworkAssets[j].ID })
		sort.Slice(current.ArtworkSources, func(i, j int) bool { return current.ArtworkSources[i].ID < current.ArtworkSources[j].ID })
		return nil
	})
	if err != nil {
		if ctx.Err() == nil {
			s.problem(err)
		}
		return
	}
	files, err := os.ReadDir(s.artDir)
	if err != nil {
		s.problem(err)
		return
	}
	for _, file := range files {
		if ctx.Err() != nil {
			return
		}
		if !file.IsDir() && !keep[file.Name()] {
			if err := os.Remove(filepath.Join(s.artDir, file.Name())); err != nil {
				s.problem(err)
			}
		}
	}
}
