package app

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"testing"
)

func seedBrowse(t *testing.T) *App {
	a := testApp(t)
	if err := a.store.Update(func(st *State) error {
		st.Sources = []Source{{ID: "source", Name: "Music"}}
		for i := 0; i < 240; i++ {
			st.Tracks = append(st.Tracks, Track{ID: fmt.Sprintf("%03d", i), SourceID: "source", Title: fmt.Sprintf("Track %03d", i), Artist: fmt.Sprintf("Artist %02d", i%12), AlbumArtist: "Album artist", Album: fmt.Sprintf("Album %02d", i%6), Year: 2012, Disc: i%2 + 1, Number: i + 1, AddedAt: int64(i + 1), PlayCount: i % 4, LastPlayed: int64(i), Folder: fmt.Sprintf("Folder %02d", i%3), Cover: "private", Lyrics: "private"})
		}
		st.Playlists = []Playlist{{ID: "normal", Name: "Normal", Tracks: []string{"200", "003", "150"}}, {ID: "smart", Name: "Smart", Smart: true, Rule: &Rule{Field: "playCount", Op: "gt", Value: 0}, Sort: "title"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return a
}
func browseURL(path string, q BrowseQuery) string {
	data, _ := json.Marshal(q)
	return path + "?query=" + url.QueryEscape(string(data))
}
func TestAlbumGenresIncludeAllTracks(t *testing.T) {
	st := State{TagSeparators: ";/", Tracks: []Track{
		{ID: "1", AlbumID: "album", Title: "First", Genre: "Rock; Pop", Disc: 1},
		{ID: "2", AlbumID: "album", Title: "Second", Genre: "rock/Jazz", Disc: 2},
		{ID: "3", AlbumID: "album", Genre: "  "},
		{ID: "4", AlbumID: "other", Genre: "Classical"},
		{ID: "5", AlbumID: "album", Genre: "Blues", Missing: true},
	}}
	for _, q := range []BrowseQuery{
		{Section: "albums", Detail: "album", PageSize: 1},
		{Section: "albums", Detail: "album", PageSize: 1, Page: 2},
		{Section: "albums", Detail: "album", Disc: 1, Search: "First"},
	} {
		page := buildBrowse(st, q)
		if len(page.Genres) != 3 {
			t.Fatalf("genres for %+v: %+v", q, page.Genres)
		}
		for i, name := range []string{"Jazz", "Pop", "Rock"} {
			if page.Genres[i] != (BrowseGenre{ID: entityID("genre", nameKey(name)), Name: name}) {
				t.Fatalf("unexpected genre: %+v", page.Genres[i])
			}
		}
	}
	genre := buildBrowse(st, BrowseQuery{Section: "genres", Detail: entityID("genre", "rock")})
	if genre.Total != 2 {
		t.Fatalf("genre link should include both matching tracks, got %d", genre.Total)
	}
}
func TestGenreBrowseUsesDatabaseIDs(t *testing.T) {
	a := testApp(t)
	if err := a.store.Update(func(st *State) error {
		st.Sources = []Source{{ID: "source", Name: "Music"}}
		st.Tracks = []Track{
			{ID: "one", SourceID: "source", Album: "Album", Artist: "Artist", Title: "One", Genre: "Alternative Rock;流行"},
			{ID: "two", SourceID: "source", Album: "Album", Artist: "Artist", Title: "Two", Genre: "alternative rock"},
			{ID: "three", SourceID: "source", Album: "Other", Artist: "Artist"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := a.store.db.QueryRow("SELECT id FROM genres WHERE name_key=?", "alternative rock").Scan(&id); err != nil {
		t.Fatal(err)
	}
	read := func(q BrowseQuery) BrowsePage {
		t.Helper()
		res := request(t, a, "GET", browseURL("/api/browse", q), nil)
		var page BrowsePage
		if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil || res.Code != 200 {
			t.Fatalf("browse: %s (%v)", res.Body.String(), err)
		}
		return page
	}
	groups := read(BrowseQuery{Section: "genres"}).Groups
	found := false
	for _, group := range groups {
		if group.ID == "__unknown__" {
			continue
		}
		var databaseID string
		if err := a.store.db.QueryRow("SELECT id FROM genres WHERE name_key=?", nameKey(group.Name)).Scan(&databaseID); err != nil || group.ID != databaseID {
			t.Fatalf("group ID differs from database: %+v, %v", group, err)
		}
		if group.ID == id {
			found = true
		}
	}
	if !found {
		t.Fatal("genre missing from list")
	}
	for _, q := range []BrowseQuery{
		{Section: "genres", Detail: id, PageSize: 1},
		{Section: "genres", Detail: id, Albums: true},
		{Section: "genres", Detail: id, Search: "no match"},
	} {
		page := read(q)
		if page.Heading != "Alternative Rock" {
			t.Fatalf("heading: %q", page.Heading)
		}
		if q.Albums && len(page.Groups) != 1 {
			t.Fatal("genre album view failed")
		}
		if q.PageSize == 1 && (page.Total != 2 || len(page.Items) != 1) {
			t.Fatal("genre pagination failed")
		}
	}
	albumID := a.store.Read().Tracks[0].AlbumID
	album := read(BrowseQuery{Section: "albums", Detail: albumID})
	if len(album.Genres) != 2 || album.Genres[0].ID != id {
		t.Fatalf("album genres: %+v", album.Genres)
	}
	res := request(t, a, "GET", browseURL("/api/queue/query", BrowseQuery{Section: "genres", Detail: id}), nil)
	var queue struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &queue); err != nil || len(queue.IDs) != 2 {
		t.Fatalf("genre queue: %s", res.Body.String())
	}
	for _, name := range []string{"Alternative Rock", "alternative rock"} {
		if read(BrowseQuery{Section: "genres", Detail: name}).Total != 0 {
			t.Fatal("legacy genre name matched")
		}
	}
	if read(BrowseQuery{Section: "genres", Detail: "__unknown__"}).Total != 1 {
		t.Fatal("untagged genre group failed")
	}
}
func TestArtistBrowseUsesDatabaseIDs(t *testing.T) {
	a := testApp(t)
	if err := a.store.Update(func(st *State) error {
		st.TagSeparators = "/"
		st.Sources = []Source{{ID: "s", Name: "Music"}}
		st.Tracks = []Track{
			{ID: "one", SourceID: "s", Title: "One", Album: "Album", Artist: "The Band/张三", AlbumArtist: "Album Artist", PlayCount: 1},
			{ID: "two", SourceID: "s", Title: "Two", Album: "Album", Artist: "the band", AlbumArtist: "Album Artist"},
			{ID: "three", SourceID: "s", Title: "Three"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st := a.store.Read()
	var id string
	if err := a.store.db.QueryRow("SELECT id FROM artists WHERE name_key=?", "the band").Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, group := range buildBrowse(st, BrowseQuery{Section: "artists"}).Groups {
		if group.ID == "__unknown__" {
			continue
		}
		var dbID string
		if err := a.store.db.QueryRow("SELECT id FROM artists WHERE name_key=?", nameKey(group.Name)).Scan(&dbID); err != nil || group.ID != dbID {
			t.Fatalf("artist ID: %+v (%v)", group, err)
		}
	}
	for _, q := range []BrowseQuery{
		{Section: "artists", Detail: id, PageSize: 1},
		{Section: "artists", Detail: id, Albums: true},
		{Section: "artists", Detail: id, Search: "no match"},
	} {
		page := buildBrowse(st, q)
		if page.Heading != "The Band" {
			t.Fatalf("heading: %q", page.Heading)
		}
		if q.Albums && len(page.Groups) != 1 {
			t.Fatal("artist albums missing")
		}
		if q.PageSize == 1 && (page.Total != 2 || len(page.Items) != 1) {
			t.Fatal("artist pagination failed")
		}
	}
	for _, name := range []string{"The Band", "the band"} {
		if buildBrowse(st, BrowseQuery{Section: "artists", Detail: name}).Total != 0 {
			t.Fatal("legacy name matched")
		}
	}
	albumArtistID := entityID("artist", "album artist")
	if buildBrowse(st, BrowseQuery{Section: "artists", Detail: albumArtistID}).Total != 2 {
		t.Fatal("album artist not matched")
	}
	album := buildBrowse(st, BrowseQuery{Section: "albums", Detail: st.Tracks[0].AlbumID})
	if len(album.Artists) != 1 || album.Artists[0].ID != albumArtistID {
		t.Fatalf("album artists: %+v", album.Artists)
	}
	res := request(t, a, "POST", "/api/tracks/resolve", map[string]any{"ids": []string{"one"}})
	var resolved struct {
		Items []Track `json:"items"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &resolved); err != nil || len(resolved.Items) != 1 || len(resolved.Items[0].Artists) != 2 || resolved.Items[0].Artists[0].ID != id {
		t.Fatalf("resolved artists: %s", res.Body.String())
	}
	queue := request(t, a, "GET", browseURL("/api/queue/query", BrowseQuery{Section: "artists", Detail: id}), nil)
	if len(resolved.Items[0].AlbumArtists) != 1 || resolved.Items[0].AlbumArtists[0].ID != albumArtistID {
		t.Fatalf("resolved album artist IDs: %+v", resolved.Items[0].AlbumArtists)
	}
	var ids struct {
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal(queue.Body.Bytes(), &ids); err != nil || len(ids.IDs) != 2 {
		t.Fatalf("artist queue: %s", queue.Body.String())
	}
	for _, group := range buildBrowse(st, BrowseQuery{Section: "artists", Preset: "topArtists"}).Groups {
		if group.ID != id && group.ID != entityID("artist", "张三") {
			t.Fatalf("home artist: %+v", group)
		}
	}
}
func TestBrowsePagesAndQueueLimit(t *testing.T) {
	a := seedBrowse(t)
	first := request(t, a, "GET", browseURL("/api/browse", BrowseQuery{Section: "tracks", Page: 1, PageSize: 25}), nil)
	var p BrowsePage
	if err := json.Unmarshal(first.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if first.Code != 200 || p.Total != 240 || len(p.Items) != 25 || p.Items[0].ID != "000" || p.Items[0].Cover != "" || p.Items[0].Lyrics != "" {
		t.Fatalf("bad page: %s", first.Body.String())
	}
	second := request(t, a, "GET", browseURL("/api/browse", BrowseQuery{Section: "tracks", Page: 2, PageSize: 25}), nil)
	json.Unmarshal(second.Body.Bytes(), &p)
	if p.Items[0].ID != "025" {
		t.Fatal("page overlap")
	}
	artists := request(t, a, "GET", browseURL("/api/browse", BrowseQuery{Section: "artists", PageSize: 5}), nil)
	json.Unmarshal(artists.Body.Bytes(), &p)
	if p.Total != 13 || len(p.Groups) != 5 {
		t.Fatalf("bad artist page: %s", artists.Body.String())
	}
	for _, g := range p.Groups {
		if len(g.Tracks) > 4 {
			t.Fatal("unbounded group preview")
		}
	}
	playlist := request(t, a, "GET", browseURL("/api/browse", BrowseQuery{Section: "playlists", Detail: "normal", PageSize: 2}), nil)
	json.Unmarshal(playlist.Body.Bytes(), &p)
	if p.Items[0].ID != "200" || p.Items[1].ID != "003" || p.Total != 3 || len(p.Playlist.Tracks) != 0 {
		t.Fatal("manual playlist order or metadata")
	}
	smart := request(t, a, "GET", browseURL("/api/browse", BrowseQuery{Section: "playlists", Detail: "smart", PageSize: 25}), nil)
	json.Unmarshal(smart.Body.Bytes(), &p)
	if p.Total != 180 || len(p.Items) != 25 {
		t.Fatal("smart pagination")
	}
	var queue struct {
		IDs   []string `json:"ids"`
		Limit int      `json:"limit"`
	}
	res := request(t, a, "GET", browseURL("/api/queue/query", BrowseQuery{Section: "tracks"}), nil)
	json.Unmarshal(res.Body.Bytes(), &queue)
	if len(queue.IDs) != 240 || queue.Limit != 500 {
		t.Fatalf("queue not capped: %s", res.Body.String())
	}
	res = request(t, a, "GET", browseURL("/api/queue/query", BrowseQuery{Section: "tracks", Start: "150"}), nil)
	json.Unmarshal(res.Body.Bytes(), &queue)
	if len(queue.IDs) != 240 || queue.IDs[0] != "000" || queue.IDs[150] != "150" {
		t.Fatal("selected track outside first page was not included")
	}
	for _, q := range []BrowseQuery{{Section: "bad"}, {Section: "tracks", PageSize: 1000}, {Section: "tracks", Rule: &Rule{Field: "bad", Op: "eq", Value: "x"}}} {
		if request(t, a, "GET", browseURL("/api/browse", q), nil).Code != 400 {
			t.Fatal("invalid query accepted")
		}
	}
}
func TestPageCacheETagsAndSmallInitialization(t *testing.T) {
	a := seedBrowse(t)
	for _, path := range []string{"/api/home", "/api/config", browseURL("/api/browse", BrowseQuery{Section: "albums", PageSize: 5})} {
		res := request(t, a, "GET", path, nil)
		if res.Code != 200 || res.Header().Get("ETag") == "" {
			t.Fatal("missing ETag")
		}
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("If-None-Match", res.Header().Get("ETag"))
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, req)
		if w.Code != 304 || w.Body.Len() != 0 {
			t.Fatal("unchanged page retransmitted")
		}
	}
	config := request(t, a, "GET", "/api/config", nil)
	var st State
	json.Unmarshal(config.Body.Bytes(), &st)
	if len(st.Tracks) != 0 || len(st.Playlists) != 0 || len(st.Sources) != 1 {
		t.Fatal("configuration downloaded music library")
	}
	if err := a.store.SetFavorite("000", true); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/config", nil)
	req.Header.Set("If-None-Match", config.Header().Get("ETag"))
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, req)
	if w.Code != 304 {
		t.Fatal("unrelated change invalidated config contents")
	}
	var home struct {
		Recent, Frequent, Unheard []Track
		Artists                   []BrowseGroup
	}
	json.Unmarshal(request(t, a, "GET", "/api/home", nil).Body.Bytes(), &home)
	if len(home.Recent) != 8 || len(home.Frequent) != 8 || len(home.Unheard) != 8 || len(home.Artists) != 8 {
		t.Fatal("homepage preview limits")
	}
	a.config.Token = "secret"
	if request(t, a, "GET", "/api/home", nil).Code != 401 {
		t.Fatal("cache bypassed authentication")
	}
}

func TestBrowseSearchAndQueueSelection(t *testing.T) {
	a := seedBrowse(t)
	var page BrowsePage
	res := request(t, a, "GET", browseURL("/api/browse", BrowseQuery{Section: "artists", Search: "Artist 01", PageSize: 1}), nil)
	if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Groups) != 1 || page.Groups[0].Name != "Artist 01" || page.Groups[0].Count != 20 {
		t.Fatalf("group search must retain complete counts: %s", res.Body.String())
	}
	if request(t, a, "GET", browseURL("/api/queue/query", BrowseQuery{Section: "tracks", Start: "gone"}), nil).Code != 404 {
		t.Fatal("missing start must not play a different track")
	}
	ids := make([]string, 201)
	if request(t, a, "POST", "/api/tracks/resolve", map[string]any{"ids": ids}).Code != 400 {
		t.Fatal("unbounded resolution accepted")
	}
}

func TestBrowseFolderSortAndSearch(t *testing.T) {
	st := State{Sources: []Source{{ID: "s", FolderTimes: map[string]FileTimes{"Alpha": {ModifiedAt: 10}, "Beta": {ModifiedAt: 20}}}}, Tracks: []Track{{ID: "a", SourceID: "s", Folder: "Alpha"}, {ID: "b", SourceID: "s", Folder: "Beta"}, {ID: "c", SourceID: "s", Folder: "Unknown"}}}
	page := buildBrowse(st, BrowseQuery{Section: "folders", Detail: "s|", Sort: "modifiedAt", Desc: true})
	if fmt.Sprint(page.Folders) != "[Beta Alpha Unknown]" {
		t.Fatalf("bad folder order: %v", page.Folders)
	}
	page = buildBrowse(st, BrowseQuery{Section: "folders", Detail: "s|", Search: "bet"})
	if fmt.Sprint(page.Folders) != "[Beta]" {
		t.Fatalf("bad folder search: %v", page.Folders)
	}
}

func TestRemovedLibraryEndpoints(t *testing.T) {
	a := testApp(t)
	for _, route := range []struct{ method, path string }{{"GET", "/api/library"}, {"GET", "/api/library/changes"}, {"POST", "/api/tracks/query"}, {"GET", "/api/playlists/memberships"}} {
		if res := request(t, a, route.method, route.path, nil); res.Code != 404 && res.Code != 405 {
			t.Fatalf("removed route %s returned %d", route.path, res.Code)
		}
	}
}

func TestAlbumTrackNumberSortKeepsDiscsTogether(t *testing.T) {
	st := State{Tracks: []Track{
		{ID: "d2t1", AlbumID: "album", Disc: 2, Number: 1},
		{ID: "d1t2", AlbumID: "album", Artist: "A", Disc: 1, Number: 2},
		{ID: "d2t2", AlbumID: "album", Disc: 2, Number: 2},
		{ID: "d1t1", AlbumID: "album", Artist: "Z", Disc: 0, Number: 1},
	}}
	for _, tc := range []struct {
		desc bool
		want []string
	}{
		{false, []string{"d1t1", "d1t2", "d2t1", "d2t2"}},
		{true, []string{"d1t2", "d1t1", "d2t2", "d2t1"}},
	} {
		tracks, _ := browseTracks(st, BrowseQuery{Section: "albums", Detail: "album", Sort: "number", Desc: tc.desc})
		if len(tracks) != len(tc.want) {
			t.Fatalf("got %d tracks", len(tracks))
		}
		for i, want := range tc.want {
			if tracks[i].ID != want {
				t.Fatalf("desc=%v index=%d got=%s want=%s", tc.desc, i, tracks[i].ID, want)
			}
		}
	}
}

func TestAlbumDefaultOrderIgnoresArtistBeforeTrackNumber(t *testing.T) {
	st := State{Tracks: []Track{
		{ID: "second", AlbumID: "album", Artist: "A", Disc: 1, Number: 2},
		{ID: "first", AlbumID: "album", Artist: "Z", Disc: 1, Number: 1},
	}}
	for _, field := range []string{"", "title", "number"} {
		tracks, _ := browseTracks(st, BrowseQuery{Section: "albums", Detail: "album", Sort: field})
		if len(tracks) != 2 || tracks[0].ID != "first" || tracks[1].ID != "second" {
			t.Fatalf("sort=%q incorrect album order: %v", field, tracks)
		}
	}
}

func TestAutomaticQueueWindow(t *testing.T) {
	a := seedBrowse(t)
	if err := a.store.Update(func(st *State) error {
		for i := 240; i < 650; i++ {
			st.Tracks = append(st.Tracks, Track{ID: fmt.Sprintf("%03d", i), Title: fmt.Sprintf("Track %03d", i)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		start       string
		desc        bool
		first, last string
	}{
		{"", false, "000", "499"}, {"250", false, "000", "499"},
		{"499", false, "000", "499"}, {"500", false, "001", "500"},
		{"649", false, "150", "649"}, {"149", true, "648", "149"},
	} {
		res := request(t, a, "GET", browseURL("/api/queue/query", BrowseQuery{Section: "tracks", Sort: "title", Desc: tc.desc, Start: tc.start, Page: 8}), nil)
		var q struct {
			IDs   []string
			Limit int
		}
		if err := json.Unmarshal(res.Body.Bytes(), &q); err != nil {
			t.Fatal(err)
		}
		if res.Code != 200 || q.Limit != 500 || len(q.IDs) != 500 || q.IDs[0] != tc.first || q.IDs[499] != tc.last {
			t.Fatalf("%+v: %s", tc, res.Body.String())
		}
	}
	res := request(t, a, "GET", browseURL("/api/queue/query", BrowseQuery{Section: "playlists", Detail: "normal", Start: "003"}), nil)
	var q struct{ IDs []string }
	json.Unmarshal(res.Body.Bytes(), &q)
	if fmt.Sprint(q.IDs) != "[200 003 150]" {
		t.Fatal(res.Body.String())
	}
	if request(t, a, "GET", browseURL("/api/queue/query", BrowseQuery{Section: "tracks", Start: "gone"}), nil).Code != 404 {
		t.Fatal("missing selection accepted")
	}
}

func TestRecentlyAddedAlbumsUseLatestTrackWithoutChangingFirstAdded(t *testing.T) {
	st := State{Tracks: []Track{
		{ID: "old", AlbumID: "old-album", Album: "Old", AddedAt: 10},
		{ID: "new", AlbumID: "new-album", Album: "New", AddedAt: 20},
		{ID: "supplement", AlbumID: "old-album", Album: "Old", AddedAt: 30},
		{ID: "missing", AlbumID: "new-album", Album: "New", AddedAt: 40, Missing: true},
	}}
	for _, q := range []BrowseQuery{
		{Section: "albums", Sort: "lastAddedAt", Desc: true, PageSize: 8},
		{Section: "albums", Preset: "recentlyAdded", PageSize: 8},
	} {
		page := buildBrowse(st, q)
		if len(page.Groups) != 2 || page.Groups[0].ID != "old-album" {
			t.Fatalf("unexpected album order: %+v", page.Groups)
		}
		if page.Groups[0].AddedAt != 10 || page.Groups[0].LastAddedAt != 30 {
			t.Fatalf("unexpected timestamps: %+v", page.Groups[0])
		}
	}
	page := buildBrowse(st, BrowseQuery{Section: "albums", Sort: "addedAt", Desc: true})
	if page.Groups[0].ID != "new-album" {
		t.Fatalf("first-added order changed: %+v", page.Groups)
	}
}

func TestRecentlyPlayedAlbumsGroupBeforePagination(t *testing.T) {
	st := State{}
	for i := 0; i < 20; i++ {
		st.Tracks = append(st.Tracks, Track{ID: fmt.Sprintf("repeat-%d", i), AlbumID: "repeat", Album: "Repeated", LastPlayed: int64(100 + i)})
	}
	for i := 1; i <= 9; i++ {
		st.Tracks = append(st.Tracks, Track{ID: fmt.Sprintf("track-%d", i), AlbumID: fmt.Sprintf("album-%d", i), Album: fmt.Sprintf("Album %d", i), LastPlayed: int64(i)})
	}
	st.Tracks = append(st.Tracks,
		Track{ID: "unplayed", AlbumID: "unplayed", Album: "Unplayed"},
		Track{ID: "unplayed-same-album", AlbumID: "repeat", Album: "Repeated"},
		Track{ID: "missing", AlbumID: "missing", Album: "Missing", LastPlayed: 200, Missing: true})
	page := buildBrowse(st, BrowseQuery{Section: "albums", Preset: "recentlyPlayed", PageSize: 8})
	if len(page.Groups) != 8 || page.Total != 11 {
		t.Fatalf("expected 8 of 11 played albums: %+v", page)
	}
	if page.Groups[0].ID != "missing" || page.Groups[1].ID != "repeat" || page.Groups[1].LastPlayed != 119 || page.Groups[1].Count != 21 {
		t.Fatalf("incorrect aggregation: %+v", page.Groups)
	}
	for i, group := range page.Groups[2:] {
		if group.ID != fmt.Sprintf("album-%d", 9-i) {
			t.Fatalf("incorrect order: %+v", page.Groups)
		}
	}
	second := buildBrowse(st, BrowseQuery{Section: "albums", Preset: "recentlyPlayed", PageSize: 8, Page: 2})
	if len(second.Groups) != 3 {
		t.Fatalf("incorrect second page: %+v", second)
	}
}
