package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func artworkFixture(t *testing.T, path string, value byte) []byte {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: value, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
func coverResponse(t *testing.T, a *App, path string) Artwork {
	t.Helper()
	response := request(t, a, "GET", path, nil)
	var art Artwork
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &art) != nil || art.URL == "" {
		t.Fatalf("invalid cover info: %d %s", response.Code, response.Body.String())
	}
	return art
}
func TestArtworkBrowserCache(t *testing.T) {
	a := testApp(t)
	root := t.TempDir()
	original := artworkFixture(t, filepath.Join(root, "cover.png"), 10)
	if err := a.store.Update(func(st *State) error {
		st.Sources = []Source{{ID: "source", Path: root}}
		st.Tracks = []Track{{ID: "track", Album: "Shared album", Artist: "Artist", SourceID: "source", Path: "track.mp3", Number: 1}, {ID: "second", Album: "Shared album", Artist: "Artist", SourceID: "source", Path: "second.mp3", Number: 2}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.scanner.refreshCovers(context.Background())
	st := a.store.Read()
	albumID := st.Tracks[0].AlbumID
	first := coverResponse(t, a, "/api/tracks/track/cover")
	tracks := buildBrowse(st, BrowseQuery{Section: "tracks"})
	if len(tracks.Items) != 2 || tracks.Items[0].Artwork == nil || *tracks.Items[0].Artwork != first {
		t.Fatal("track list omitted artwork metadata")
	}

	if first != coverResponse(t, a, "/api/albums/"+albumID+"/cover") || first != coverResponse(t, a, "/api/tracks/second/cover") {
		t.Fatal("same source did not share URL")
	}
	get := func(path, etag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("If-None-Match", etag)
		res := httptest.NewRecorder()
		a.Handler().ServeHTTP(res, req)
		return res
	}
	downloaded := get(first.URL, "")
	if downloaded.Code != 200 || !bytes.Equal(downloaded.Body.Bytes(), original) || downloaded.Header().Get("Content-Type") != "image/png" || !strings.Contains(downloaded.Header().Get("Cache-Control"), "immutable") {
		t.Fatal("invalid image response", downloaded.Code)
	}
	if cached := get(first.URL, downloaded.Header().Get("ETag")); cached.Code != 304 || cached.Body.Len() != 0 {
		t.Fatal("image was retransmitted")
	}
	// Metadata and downloads survive removal of the original file, without another lookup.
	os.Remove(filepath.Join(root, "cover.png"))
	if coverResponse(t, a, "/api/tracks/track/cover") != first || get(first.URL, "").Code != 200 {
		t.Fatal("query accessed original source")
	}
	reopened, err := OpenStore(filepath.Join(a.config.DataDir, "harmonia.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(reopened.Read().ArtworkAssets) != 1 || len(reopened.Read().ArtworkSources) != 1 {
		t.Fatal("artwork metadata not persisted")
	}
	artworkFixture(t, filepath.Join(root, "cover.png"), 20)
	a.scanner.refreshCovers(context.Background())
	changed := coverResponse(t, a, "/api/tracks/track/cover")
	if changed.URL == first.URL || get(first.URL, "").Code != 404 {
		t.Fatal("obsolete artwork retained")
	}
	_ = a.store.Update(func(st *State) error { st.Tracks[0].Missing = true; return nil })
	a.scanner.refreshCovers(context.Background())
	if get(changed.URL, "").Code != 200 {
		t.Fatal("shared image removed too early")
	}
	_ = a.store.Update(func(st *State) error { st.Tracks[1].Missing = true; return nil })
	a.scanner.refreshCovers(context.Background())
	if get(changed.URL, "").Code != 404 || len(a.store.Read().ArtworkAssets) != 0 {
		t.Fatal("unreferenced image not collected")
	}
	if files, _ := os.ReadDir(a.scanner.artDir); len(files) != 0 {
		t.Fatal("orphan cache files retained")
	}
	if _, err := os.Stat(filepath.Join(root, "cover.png")); err != nil {
		t.Fatal("original image deleted")
	}
}

func TestDiscDirectoryNames(t *testing.T) {
	// Test control-character whitespace without creating invalid Windows paths.
	for _, name := range []string{"CD1", "cd 2", "Cd  03", "Cd\t03"} {
		if !discDirectory.MatchString(name) {
			t.Errorf("disc directory not recognized: %q", name)
		}
	}
	for _, name := range []string{"CD", "CD one", "other", "CD1 bonus"} {
		if discDirectory.MatchString(name) {
			t.Errorf("non-disc directory recognized: %q", name)
		}
	}
}

func TestArtworkDiscDirectoriesAndFirstTrack(t *testing.T) {
	for _, dir := range []string{"CD1", "cd 2", "Cd  03"} {
		t.Run(dir, func(t *testing.T) {
			a := testApp(t)
			root := t.TempDir()
			parent := artworkFixture(t, filepath.Join(root, "cover.png"), 1)
			artworkFixture(t, filepath.Join(root, dir, "cover.png"), 2)
			artworkFixture(t, filepath.Join(root, "other", "cover.png"), 3)
			_ = a.store.Update(func(st *State) error {
				st.Sources = []Source{{ID: "s", Path: root}}
				st.Tracks = []Track{{ID: "later", SourceID: "s", Path: "other/t.mp3", Folder: "other", Album: "A", Artist: "Artist", Disc: 2, Number: 1}, {ID: "first", SourceID: "s", Path: dir + "/t.mp3", Folder: dir, Album: "A", Artist: "Artist", Disc: 1, Number: 1}}
				return nil
			})
			a.scanner.refreshCovers(context.Background())
			first := coverResponse(t, a, "/api/tracks/first/cover")
			later := coverResponse(t, a, "/api/tracks/later/cover")
			if first == later {
				t.Fatal("per-track covers were collapsed")
			}
			if response := request(t, a, "GET", first.URL, nil); !bytes.Equal(response.Body.Bytes(), parent) {
				t.Fatal("disc folder image overrode parent")
			}
			st := a.store.Read()
			if coverResponse(t, a, "/api/albums/"+st.Tracks[0].AlbumID+"/cover") != first {
				t.Fatal("album did not use first track")
			}
			page := buildBrowse(st, BrowseQuery{Section: "albums"})
			artists := buildBrowse(st, BrowseQuery{Section: "artists"})
			if len(page.Groups) != 1 || page.Groups[0].Artwork == nil || *page.Groups[0].Artwork != first || len(artists.Groups) != 1 || artists.Groups[0].Artwork == nil || *artists.Groups[0].Artwork != first {
				t.Fatal("bulk collection artwork missing")
			}
			_ = a.store.Update(func(st *State) error {
				st.Tracks[1].ArtworkRevision = ""
				st.Tracks[1].HasCover = false
				st.Tracks[1].Cover = ""
				return nil
			})
			if request(t, a, "GET", "/api/albums/"+st.Tracks[0].AlbumID+"/cover", nil).Code != 404 {
				t.Fatal("album fell through to later track")
			}
		})
	}
}

func TestArtworkCleanupSkippedOnFailureOrCancellation(t *testing.T) {
	a := testApp(t)
	root := t.TempDir()
	artworkFixture(t, filepath.Join(root, "cover.png"), 1)
	_ = a.store.Update(func(st *State) error {
		st.Sources = []Source{{ID: "s", Path: root}}
		st.Tracks = []Track{{ID: "t", SourceID: "s", Path: "t.mp3"}}
		return nil
	})
	a.scanner.refreshCovers(context.Background())
	art := coverResponse(t, a, "/api/tracks/t/cover")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.scanner.refreshCovers(ctx)
	os.RemoveAll(root)
	a.scanner.run(context.Background(), false)
	if request(t, a, "GET", art.URL, nil).Code != 200 || len(a.store.Read().ArtworkAssets) != 1 {
		t.Fatal("failed scan deleted cached artwork")
	}
}

func TestDiscDirectoryFallsBackToOwnEmbeddedImage(t *testing.T) {
	a := testApp(t)
	root := t.TempDir()
	dir := filepath.Join(root, "cD 1")
	artworkFixture(t, filepath.Join(dir, "cover.png"), 99) // Must be ignored, even without a parent cover.
	embeddedImage := filepath.Join(t.TempDir(), "embedded.png")
	expected := artworkFixture(t, embeddedImage, 42)
	audio := filepath.Join(t.TempDir(), "input.flac")
	fixture(t, audio, "Embedded")
	target := filepath.Join(dir, "track.flac")
	if output, err := exec.Command("ffmpeg", "-v", "error", "-i", audio, "-i", embeddedImage, "-map", "0:a", "-map", "1:v", "-c", "copy", "-disposition:v", "attached_pic", target).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", output, err)
	}
	_ = a.store.Update(func(st *State) error { st.Sources = []Source{{ID: "s", Path: root}}; return nil })
	scanNow(t, a, false)
	track := a.store.Read().Tracks[0]
	if response := request(t, a, "GET", track.Artwork.URL, nil); !bytes.Equal(response.Body.Bytes(), expected) {
		t.Fatal("did not use this track's embedded image")
	}
	// The persisted source fingerprint avoids extracting again on an unchanged scan.
	a.scanner.ffmpeg = filepath.Join(t.TempDir(), "missing-ffmpeg")
	a.scanner.refreshCovers(context.Background())
	if len(a.scanner.Status().Errors) != 0 {
		t.Fatal("unchanged artwork was re-extracted")
	}
	info := coverResponse(t, a, "/api/tracks/"+track.ID+"/cover")
	os.Remove(target)
	if request(t, a, "GET", info.URL, nil).Code != 200 {
		t.Fatal("download unexpectedly depends on original audio")
	}
	scanNow(t, a, false)
	if request(t, a, "GET", info.URL, nil).Code != 404 {
		t.Fatal("missing track cache survived successful library refresh")
	}
}

func TestMissingEmbeddedArtworkIsPersisted(t *testing.T) {
	a := testApp(t)
	root := t.TempDir()
	fixture(t, filepath.Join(root, "plain.flac"), "No picture")
	_ = a.store.Update(func(st *State) error { st.Sources = []Source{{ID: "s", Path: root}}; return nil })
	scanNow(t, a, false)
	st := a.store.Read()
	if len(st.ArtworkSources) != 1 || st.ArtworkSources[0].ArtworkID != "" || st.Tracks[0].Artwork != nil {
		t.Fatal("negative result not persisted")
	}
	a.scanner.ffmpeg = filepath.Join(t.TempDir(), "missing-ffmpeg")
	a.scanner.refreshCovers(context.Background())
	if len(a.scanner.Status().Errors) != 0 {
		t.Fatal("negative result was needlessly retried")
	}
}

func TestArtistArtworkIsIndependentOfFilteredTrackOrder(t *testing.T) {
	st := emptyState()
	st.Tracks = []Track{
		{ID: "two", Artist: "Artist", AlbumID: "b", Disc: 1, Number: 1, ArtworkRevision: "b-cover"},
		{ID: "one", Artist: "Artist", AlbumID: "a", Disc: 1, Number: 1, ArtworkRevision: "a-cover"},
		{ID: "later", Artist: "Artist", AlbumID: "a", Disc: 1, Number: 2, ArtworkRevision: "other-cover"},
	}
	for _, selected := range [][]Track{st.Tracks, {st.Tracks[2]}} {
		groups := browseGroups(st, selected, "artists", BrowseQuery{})
		if len(groups) != 1 || groups[0].Artwork == nil || groups[0].Artwork.Revision != "a-cover" {
			t.Fatal("artist artwork depends on filtered list")
		}
	}
	detail := buildBrowse(st, BrowseQuery{Section: "artists", Detail: entityID("artist", "artist"), Search: "no match"})
	if detail.Artwork == nil || detail.Artwork.Revision != "a-cover" || detail.Heading != "Artist" {
		t.Fatal("artist ID detail lost artwork or display name under filtering")
	}
	st.Tracks[1].ArtworkRevision = ""
	groups := browseGroups(st, st.Tracks, "artists", BrowseQuery{})
	if groups[0].Artwork.Revision != "b-cover" {
		t.Fatal("artist used later track instead of next album")
	}
}

func TestArtworkSchemaRejectsPreviousDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "previous.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("PRAGMA user_version=2"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if store, err := OpenStore(path); err == nil {
		store.Close()
		t.Fatal("old schema was accepted")
	}
}

func TestArtworkCacheRootDoesNotFallBackToStoredPaths(t *testing.T) {
	a := testApp(t)
	root := t.TempDir()
	artworkFixture(t, filepath.Join(root, "cover.png"), 17)
	if err := a.store.Update(func(st *State) error {
		st.Sources = []Source{{ID: "s", Path: root}}
		st.Tracks = []Track{{ID: "track", SourceID: "s", Path: "track.mp3"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.scanner.refreshCovers(context.Background())
	info := coverResponse(t, a, "/api/tracks/track/cover")
	previous := a.store.Read().ArtworkAssets[0].Path
	a.config.CacheDir = t.TempDir()
	a.scanner.artDir = filepath.Join(a.config.CacheDir, "artwork")
	if err := os.MkdirAll(a.scanner.artDir, 0755); err != nil {
		t.Fatal(err)
	}
	if request(t, a, "GET", info.URL, nil).Code != 404 {
		t.Fatal("read image from previous cache root")
	}
	a.scanner.refreshCovers(context.Background())
	if errors := a.scanner.Status().Errors; len(errors) > 0 {
		t.Fatal(errors)
	}
	if request(t, a, "GET", info.URL, nil).Code != 200 {
		t.Fatal("image was not rebuilt in new cache root")
	}
	asset := a.store.Read().ArtworkAssets[0]
	if filepath.Dir(asset.Path) != a.scanner.artDir {
		t.Fatal("persisted path retained previous cache root")
	}
	if _, err := os.Stat(previous); err != nil {
		t.Fatal("previous cache was moved or deleted", err)
	}
}
