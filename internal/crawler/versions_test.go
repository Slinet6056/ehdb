package crawler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/slinet/ehdb/internal/config"
	"github.com/slinet/ehdb/internal/database"
)

func TestAPIGidUnmarshal(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    database.APIGid
		wantErr bool
	}{
		{name: "string gid", input: `"4442606"`, want: 4442606},
		{name: "numeric gid", input: `4442606`, want: 4442606},
		{name: "zero string", input: `"0"`, want: 0},
		{name: "zero number", input: `0`, want: 0},
		{name: "empty string", input: `""`, want: 0},
		{name: "null", input: `null`, want: 0},
		{name: "invalid string", input: `"not-a-gid"`, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got database.APIGid
			err := json.Unmarshal([]byte(tc.input), &got)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Unmarshal(%s) err = %v, wantErr = %t", tc.input, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Fatalf("Unmarshal(%s) = %d, want %d", tc.input, got, tc.want)
			}
		})
	}
}

func TestVersionFields(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	equalPtr := func(a, b *int) bool {
		if a == nil || b == nil {
			return a == b
		}
		return *a == *b
	}

	tests := []struct {
		name         string
		meta         database.GalleryMetadata
		wantRoot     *int
		wantReplaced bool
	}{
		{
			name:         "standalone gallery",
			meta:         database.GalleryMetadata{Gid: 100},
			wantRoot:     nil,
			wantReplaced: false,
		},
		{
			name:         "root version replaced by newer version",
			meta:         database.GalleryMetadata{Gid: 4442606, CurrentGid: 4443873},
			wantRoot:     nil,
			wantReplaced: true,
		},
		{
			name:         "intermediate version",
			meta:         database.GalleryMetadata{Gid: 4443873, ParentGid: 4442606, CurrentGid: 4444528, FirstGid: 4442606},
			wantRoot:     intPtr(4442606),
			wantReplaced: true,
		},
		{
			name:         "latest version",
			meta:         database.GalleryMetadata{Gid: 4444691, ParentGid: 4444558, FirstGid: 4442606},
			wantRoot:     intPtr(4442606),
			wantReplaced: false,
		},
		{
			name:         "falls back to parent_gid when first_gid missing",
			meta:         database.GalleryMetadata{Gid: 200, ParentGid: 100},
			wantRoot:     intPtr(100),
			wantReplaced: false,
		},
		{
			name:         "ignores self current_gid",
			meta:         database.GalleryMetadata{Gid: 300, CurrentGid: 300},
			wantRoot:     nil,
			wantReplaced: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotRoot, gotReplaced := versionFields(tc.meta)
			if !equalPtr(gotRoot, tc.wantRoot) || gotReplaced != tc.wantReplaced {
				t.Fatalf("versionFields() = (%v, %t), want (%v, %t)", gotRoot, gotReplaced, tc.wantRoot, tc.wantReplaced)
			}
		})
	}
}

func makeChainFixture() map[int]database.GalleryMetadata {
	return map[int]database.GalleryMetadata{
		4442606: {
			Gid: 4442606, Token: "1111111111", Title: "v1", Category: "Doujinshi",
			Posted: "1798612526", Filecount: "10", Filesize: 1000, Rating: "4.50", Torrentcount: "0",
			CurrentGid: 4443873, CurrentKey: "2222222222",
		},
		4443873: {
			Gid: 4443873, Token: "2222222222", Title: "v2", Category: "Doujinshi",
			Posted: "1798650389", Filecount: "11", Filesize: 1100, Rating: "4.50", Torrentcount: "0",
			ParentGid: 4442606, ParentKey: "1111111111",
			CurrentGid: 4444528, CurrentKey: "3333333333",
			FirstGid: 4442606, FirstKey: "1111111111",
		},
		4444528: {
			Gid: 4444528, Token: "3333333333", Title: "v3", Category: "Doujinshi",
			Posted: "1798666315", Filecount: "12", Filesize: 1200, Rating: "4.50", Torrentcount: "0",
			ParentGid: 4443873, ParentKey: "2222222222",
			CurrentGid: 4444558, CurrentKey: "4444444444",
			FirstGid: 4442606, FirstKey: "1111111111",
		},
		4444558: {
			Gid: 4444558, Token: "4444444444", Title: "v4", Category: "Doujinshi",
			Posted: "1798667533", Filecount: "13", Filesize: 1300, Rating: "4.50", Torrentcount: "0",
			ParentGid: 4444528, ParentKey: "3333333333",
			CurrentGid: 4444691, CurrentKey: "5555555555",
			FirstGid: 4442606, FirstKey: "1111111111",
		},
		4444691: {
			Gid: 4444691, Token: "5555555555", Title: "v5", Category: "Doujinshi",
			Posted: "1798672349", Filecount: "14", Filesize: 1400, Rating: "4.50", Torrentcount: "0",
			ParentGid: 4444558, ParentKey: "4444444444",
			FirstGid: 4442606, FirstKey: "1111111111",
		},
	}
}

func newMockAPIServer(t *testing.T, fixture map[int]database.GalleryMetadata, counts map[int]int) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Gidlist [][2]any `json:"gidlist"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(req.Gidlist) > 25 {
			t.Errorf("batch exceeded 25 items: %d", len(req.Gidlist))
		}
		resp := struct {
			Gmetadata []database.GalleryMetadata `json:"gmetadata"`
		}{}
		for _, pair := range req.Gidlist {
			gid := int(pair[0].(float64))
			token := pair[1].(string)
			if counts != nil {
				counts[gid]++
			}
			m, ok := fixture[gid]
			if !ok || (m.Token != "" && m.Token != token) {
				resp.Gmetadata = append(resp.Gmetadata, database.GalleryMetadata{
					Gid:   gid,
					Error: "Key missing, or incorrect key provided",
				})
				continue
			}
			resp.Gmetadata = append(resp.Gmetadata, m)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func TestFetchMetadataForItemsWalksVersionChain(t *testing.T) {
	tests := []struct {
		name string
		seed GalleryListItem
	}{
		{name: "from latest walks backwards", seed: GalleryListItem{Gid: "4444691", Token: "5555555555"}},
		{name: "from root walks forwards", seed: GalleryListItem{Gid: "4442606", Token: "1111111111"}},
		{name: "from middle walks both directions", seed: GalleryListItem{Gid: "4444528", Token: "3333333333"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture := makeChainFixture()
			counts := make(map[int]int)
			server := newMockAPIServer(t, fixture, counts)
			defer server.Close()

			host := server.Listener.Addr().String()
			gc := &GalleryCrawler{
				client: &Client{httpClient: server.Client(), host: host, cookies: map[string]string{}},
				cfg:    &config.CrawlerConfig{Host: host},
				logger: zap.NewNop(),
			}

			all, seeds, err := gc.fetchMetadataForItems(t.Context(), []GalleryListItem{tc.seed})
			if err != nil {
				t.Fatalf("fetchMetadataForItems failed: %v", err)
			}
			if len(all) != len(fixture) {
				t.Fatalf("got %d galleries, want %d", len(all), len(fixture))
			}
			if len(seeds) != 1 {
				t.Fatalf("got %d seeds, want 1", len(seeds))
			}
			for gid := range fixture {
				if counts[gid] != 1 {
					t.Fatalf("gallery %d requested %d times, want 1", gid, counts[gid])
				}
			}
		})
	}
}

func TestFetchMetadataForItemsHandlesBrokenLinksAndCycles(t *testing.T) {
	fixture := map[int]database.GalleryMetadata{
		10: {
			Gid: 10, Token: "aaaaaaaaaa", Title: "cycle-a", Category: "Doujinshi",
			Posted: "1798672349", Filecount: "10", Filesize: 100, Rating: "4.00", Torrentcount: "0",
			ParentGid: 20, ParentKey: "bbbbbbbbbb",
			FirstGid: 30, FirstKey: "", // Missing key should warn and skip, not fail
		},
		20: {
			Gid: 20, Token: "bbbbbbbbbb", Title: "cycle-b", Category: "Doujinshi",
			Posted: "1798672300", Filecount: "10", Filesize: 100, Rating: "4.00", Torrentcount: "0",
			ParentGid: 40, ParentKey: "dddddddddd", // Points to deleted gallery returning API error
			CurrentGid: 10, CurrentKey: "aaaaaaaaaa",
		},
	}

	server := newMockAPIServer(t, fixture, nil)
	defer server.Close()

	host := server.Listener.Addr().String()
	gc := &GalleryCrawler{
		client: &Client{httpClient: server.Client(), host: host, cookies: map[string]string{}},
		cfg:    &config.CrawlerConfig{Host: host},
		logger: zap.NewNop(),
	}

	all, seeds, err := gc.fetchMetadataForItems(t.Context(), []GalleryListItem{{Gid: "10", Token: "aaaaaaaaaa"}})
	if err != nil {
		t.Fatalf("fetchMetadataForItems failed: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("got %d results (10, 20, 40-error), want 3", len(all))
	}

	// Linked gallery 40 returned API error; incremental sync must NOT fail on a linked gallery error.
	if err := checkIncrementalMetadata(all, seeds); err != nil {
		t.Fatalf("checkIncrementalMetadata should ignore linked error, got %v", err)
	}

	// If a seed itself returns an API error, incremental sync MUST fail.
	if err := checkIncrementalMetadata([]database.GalleryMetadata{{Gid: 10, Error: "Key missing"}}, seeds); err == nil {
		t.Fatal("checkIncrementalMetadata should fail when seed has error")
	}
}

// Run against an empty disposable database, e.g.
// docker run --rm -e POSTGRES_DB=ehdb_sync_test -e POSTGRES_PASSWORD=test -p 127.0.0.1:55432:5432 postgres:17
// EHDB_TEST_POSTGRES_PORT=55432 go test ./internal/crawler -run '^TestVersionChainSyncIntegration$' -count=1
func TestVersionChainSyncIntegration(t *testing.T) {
	port := os.Getenv("EHDB_TEST_POSTGRES_PORT")
	if port == "" {
		t.Skip("set EHDB_TEST_POSTGRES_PORT to run the PostgreSQL integration test")
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DatabaseConfig{Host: "127.0.0.1", Port: n, DBName: "ehdb_sync_test", User: "postgres", Password: "test", SSLMode: "disable"}
	if err := database.Init(&cfg, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	ctx := t.Context()
	db := database.GetPool()
	_, err = db.Exec(ctx, `
		DROP TABLE IF EXISTS public.sync_state, gallery, tag, torrent;
		DROP FUNCTION IF EXISTS refresh_all_stats(boolean);
		CREATE TABLE gallery (
			gid INTEGER PRIMARY KEY,
			token CHAR(10) NOT NULL,
			archiver_key VARCHAR(60) NOT NULL DEFAULT '',
			title VARCHAR(512) NOT NULL,
			title_jpn VARCHAR(512) NOT NULL DEFAULT '',
			category VARCHAR(15) NOT NULL,
			thumb VARCHAR(150) NOT NULL DEFAULT '',
			uploader VARCHAR(50) DEFAULT NULL,
			posted TIMESTAMPTZ NOT NULL,
			filecount INTEGER NOT NULL,
			filesize BIGINT NOT NULL,
			expunged BOOLEAN NOT NULL DEFAULT FALSE,
			removed BOOLEAN NOT NULL DEFAULT FALSE,
			replaced BOOLEAN NOT NULL DEFAULT FALSE,
			rating NUMERIC(4,2) NOT NULL DEFAULT 0.00,
			torrentcount INTEGER NOT NULL DEFAULT 0,
			root_gid INTEGER DEFAULT NULL,
			bytorrent BOOLEAN NOT NULL DEFAULT FALSE,
			tags JSONB NOT NULL DEFAULT '[]'::jsonb
		);
		CREATE TABLE tag (
			id SERIAL PRIMARY KEY,
			name VARCHAR(200) NOT NULL UNIQUE
		);
		CREATE TABLE torrent (
			id INTEGER NOT NULL,
			gid INTEGER NOT NULL,
			name VARCHAR(300) NOT NULL,
			hash CHAR(40) DEFAULT NULL,
			addedstr VARCHAR(20) DEFAULT NULL,
			fsizestr VARCHAR(15) DEFAULT NULL,
			uploader VARCHAR(50) NOT NULL,
			expunged BOOLEAN NOT NULL DEFAULT FALSE,
			PRIMARY KEY (id, gid)
		);
		CREATE FUNCTION refresh_all_stats(boolean) RETURNS void LANGUAGE sql AS $$ $$;
	`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec(ctx, `DROP TABLE IF EXISTS public.sync_state, gallery, tag, torrent; DROP FUNCTION IF EXISTS refresh_all_stats(boolean);`)
	}()

	fixture := makeChainFixture()
	fixture[5000001] = database.GalleryMetadata{
		Gid: 5000001, Token: "9999999999", Title: "standalone", Category: "Manga",
		Posted: "1798672400", Filecount: "20", Filesize: 2000, Rating: "4.80", Torrentcount: "1",
		Tags: []string{"language:english"},
	}

	failLinked := false
	origBackoff := transientBaseBackoff
	transientBaseBackoff = time.Millisecond
	t.Cleanup(func() { transientBaseBackoff = origBackoff })
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api.php":
			var req struct {
				Gidlist [][2]any `json:"gidlist"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if failLinked {
				for _, pair := range req.Gidlist {
					if int(pair[0].(float64)) == 4443873 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
				}
			}
			resp := struct {
				Gmetadata []database.GalleryMetadata `json:"gmetadata"`
			}{}
			for _, pair := range req.Gidlist {
				gid := int(pair[0].(float64))
				if m, ok := fixture[gid]; ok {
					resp.Gmetadata = append(resp.Gmetadata, m)
				} else {
					resp.Gmetadata = append(resp.Gmetadata, database.GalleryMetadata{Gid: gid, Error: "Key missing"})
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)

		case r.URL.Path == "/torrents.php":
			if r.URL.Query().Get("page") == "" {
				fmt.Fprint(w, `<a href="gallerytorrents.php?gid=4444691&t=5555555555&gtid=2422700">link</a><a href="gallerytorrents.php?gid=100&t=0000000000&gtid=2422600">old</a>`)
			}

		case r.URL.Path == "/gallerytorrents.php":
			gid := r.URL.Query().Get("gid")
			if gid == "6000001" {
				fmt.Fprint(w, `https://ehtracker.org/6000001/announce name="gtid" value="2422800" Posted:<x>2026-12-31 07:00</x> Size:>1.0 MiB</x> Uploader:user</x> 0123456789abcdef0123456789abcdef01234567.torrent">t1</a></td></tr></table>`)
				return
			}
			fmt.Fprint(w, `https://ehtracker.org/4442606/announce name="gtid" value="2422700" Posted:<x>2026-12-31 07:15</x> Size:>2.0 MiB</x> Uploader:user</x> abcdef0123456789abcdef0123456789abcdef01.torrent">t2</a></td></tr></table>`)

		default:
			// List pages: first page has 4444691 and 5000001; subsequent pages have old items to stop pagination.
			next := r.URL.Query().Get("next")
			w.Header().Set("Content-Type", "text/html; charset=UTF-8")
			if next == "" || next == "5000001" {
				fmt.Fprint(w, `<div class="searchnav"></div><a gid=5000001&amp;t=9999999999&x=1 class="posted_1">2026-12-30 23:13</a><a gid=4444691&amp;t=5555555555&x=1 class="posted_2">2026-12-30 23:12</a>`)
				return
			}
			fmt.Fprint(w, `<div class="searchnav"></div><a gid=100&amp;t=0000000000&x=1 class="posted_3">2020-01-01 00:00</a>`)
		}
	}))
	defer server.Close()

	host := server.Listener.Addr().String()
	newGC := func(offset int) *GalleryCrawler {
		return &GalleryCrawler{
			client:     &Client{httpClient: server.Client(), host: host, cookies: map[string]string{}},
			cfg:        &config.CrawlerConfig{Host: host, Offset: offset, RetryTimes: 0},
			logger:     zap.NewNop(),
			retryTimes: 0,
		}
	}

	assertRow := func(gid int, wantRoot *int, wantReplaced bool, wantByTorrent bool) {
		t.Helper()
		var gotRoot *int
		var gotReplaced, gotByTorrent bool
		err := db.QueryRow(ctx, `SELECT root_gid, replaced, bytorrent FROM gallery WHERE gid = $1`, gid).
			Scan(&gotRoot, &gotReplaced, &gotByTorrent)
		if err != nil {
			t.Fatalf("query gallery %d: %v", gid, err)
		}
		sameRoot := (gotRoot == nil && wantRoot == nil) || (gotRoot != nil && wantRoot != nil && *gotRoot == *wantRoot)
		if !sameRoot || gotReplaced != wantReplaced || gotByTorrent != wantByTorrent {
			t.Fatalf("gallery %d = (root=%v, replaced=%t, bytorrent=%t), want (root=%v, replaced=%t, bytorrent=%t)",
				gid, gotRoot, gotReplaced, gotByTorrent, wantRoot, wantReplaced, wantByTorrent)
		}
	}
	intPtr := func(v int) *int { return &v }

	// Seed DB mimicking Neon state: 4442606, 4444528, 4444691 exist with NULL root_gid and replaced=false;
	// 4443873 and 4444558 are missing; standalone 5000001 already has root_gid=5000001.
	_, err = db.Exec(ctx, `
		INSERT INTO gallery (gid, token, title, category, posted, filecount, filesize, root_gid, replaced, bytorrent) VALUES
		(4442606, '1111111111', 'old-v1', 'Doujinshi', to_timestamp(1798612526), 10, 1000, NULL, false, false),
		(4444528, '3333333333', 'old-v3', 'Doujinshi', to_timestamp(1798666315), 12, 1200, NULL, false, false),
		(4444691, '5555555555', 'old-v5', 'Doujinshi', to_timestamp(1798672349), 14, 1400, NULL, false, false),
		(5000001, '9999999999', 'old-standalone', 'Manga', to_timestamp(1798672400), 20, 2000, 5000001, false, false)
	`)
	if err != nil {
		t.Fatal(err)
	}
	// Pin initial sync cursor before 4444691 so list scan stops cleanly.
	_, err = db.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS public.sync_state (
			host TEXT NOT NULL, task TEXT NOT NULL, cursor BIGINT,
			status TEXT NOT NULL DEFAULT 'pending', started_at TIMESTAMPTZ,
			finished_at TIMESTAMPTZ, last_success_at TIMESTAMPTZ,
			PRIMARY KEY (host, task)
		)
	`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(ctx, `INSERT INTO public.sync_state (host, task, cursor) VALUES ($1, 'gallery', 1798670000), ($1, 'torrent', 2422600)`, host)
	if err != nil {
		t.Fatal(err)
	}

	// 1. If fetching a linked version fails with HTTP 500, Sync must fail and preserve cursor.
	failLinked = true
	if err := newGC(0).Sync(ctx); err == nil {
		t.Fatal("expected Sync to fail when linked version API call fails")
	}
	var cursor int64
	if err := db.QueryRow(ctx, `SELECT cursor FROM public.sync_state WHERE host = $1 AND task = 'gallery'`, host).Scan(&cursor); err != nil {
		t.Fatal(err)
	}
	if cursor != 1798670000 {
		t.Fatalf("cursor moved on failed sync: got %d, want 1798670000", cursor)
	}

	// 2. Normal Sync (offset=0, force=false) recovers both missing versions AND updates version state on existing ones.
	failLinked = false
	if err := newGC(0).Sync(ctx); err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	assertRow(4442606, nil, true, false)
	assertRow(4443873, intPtr(4442606), true, false)
	assertRow(4444528, intPtr(4442606), true, false)
	assertRow(4444558, intPtr(4442606), true, false)
	assertRow(4444691, intPtr(4442606), false, false)
	assertRow(5000001, intPtr(5000001), false, false) // Existing root_gid preserved!

	if err := db.QueryRow(ctx, `SELECT cursor FROM public.sync_state WHERE host = $1 AND task = 'gallery'`, host).Scan(&cursor); err != nil {
		t.Fatal(err)
	}
	if cursor <= 1798670000 {
		t.Fatalf("cursor did not advance after successful sync: %d", cursor)
	}

	// 3. Backfill discovers missing intermediate version even when listed latest gallery already exists,
	// and repairs stale root_gid/replaced on existing rows without overwriting their title.
	_, err = db.Exec(ctx, `
		DELETE FROM gallery WHERE gid = 4443873;
		UPDATE gallery SET root_gid = NULL, replaced = false, title = 'keep-me' WHERE gid = 4444528;
	`)
	if err != nil {
		t.Fatal(err)
	}
	bfCrawler := newGC(0)
	bfCrawler.cfg.BackfillStart = 1798670000
	bfCrawler.cfg.BackfillEnd = 1798675000
	if err := bfCrawler.Backfill(ctx); err != nil {
		t.Fatalf("Backfill failed: %v", err)
	}
	assertRow(4443873, intPtr(4442606), true, false)
	assertRow(4444528, intPtr(4442606), true, false)
	var title string
	if err := db.QueryRow(ctx, `SELECT title FROM gallery WHERE gid = 4444528`).Scan(&title); err != nil || title != "keep-me" {
		t.Fatalf("backfill overwrote existing title: got %q err %v", title, err)
	}

	// 4. Fetch (used by Neon resync) recovers missing chain members starting from root.
	_, err = db.Exec(ctx, `DELETE FROM gallery WHERE gid = 4444558`)
	if err != nil {
		t.Fatal(err)
	}
	fetcher := &Fetcher{crawler: newGC(0), logger: zap.NewNop()}
	if err := fetcher.Fetch(ctx, []string{"4442606/1111111111"}); err != nil {
		t.Fatalf("Fetch failed: %v", err)
	}
	assertRow(4444558, intPtr(4442606), true, false)

	// 4b. Resyncer recovers missing chain members for recent galleries.
	_, err = db.Exec(ctx, `
		DELETE FROM gallery WHERE gid = 4443873;
		UPDATE gallery SET posted = now() WHERE gid = 4444691;
	`)
	if err != nil {
		t.Fatal(err)
	}
	resyncer := &Resyncer{crawler: newGC(0), logger: zap.NewNop()}
	if err := resyncer.Resync(ctx, 24); err != nil {
		t.Fatalf("Resync failed: %v", err)
	}
	assertRow(4443873, intPtr(4442606), true, false)

	// 5. TorrentCrawler imports missing gallery AND its version chain with bytorrent=true;
	// subsequent gallery Sync clears bytorrent=false even with offset=0.
	_, err = db.Exec(ctx, `DELETE FROM gallery WHERE gid IN (4442606, 4443873, 4444528, 4444558, 4444691)`)
	if err != nil {
		t.Fatal(err)
	}
	tc := &TorrentCrawler{
		client:     &Client{httpClient: server.Client(), host: host, cookies: map[string]string{}},
		cfg:        &config.CrawlerConfig{Host: host, RetryTimes: 0},
		logger:     zap.NewNop(),
		retryTimes: 0,
	}
	if err := tc.Sync(ctx); err != nil {
		t.Fatalf("TorrentCrawler.Sync failed: %v", err)
	}
	assertRow(4442606, nil, true, true)
	assertRow(4443873, intPtr(4442606), true, true)
	assertRow(4444691, intPtr(4442606), false, true)

	_, err = db.Exec(ctx, `UPDATE public.sync_state SET cursor = 1798670000 WHERE host = $1 AND task = 'gallery'`, host)
	if err != nil {
		t.Fatal(err)
	}
	if err := newGC(0).Sync(ctx); err != nil {
		t.Fatalf("Gallery Sync after torrent-sync failed: %v", err)
	}
	assertRow(4444691, intPtr(4442606), false, false)
	assertRow(4443873, intPtr(4442606), true, false)

	// 6. TorrentImporter processing an older v1 must NOT mark an already-linked newer v2 as replaced.
	_, err = db.Exec(ctx, `
		INSERT INTO gallery (gid, token, title, category, posted, filecount, filesize, root_gid, replaced, bytorrent) VALUES
		(6000001, 'aaaaaaaaaa', 'chain-v1', 'Doujinshi', $1, 10, 1000, NULL, false, false),
		(6000002, 'bbbbbbbbbb', 'chain-v2', 'Doujinshi', $1, 10, 1000, 6000001, false, false)
	`, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	ti := &TorrentImporter{
		client:     &Client{httpClient: server.Client(), host: host, cookies: map[string]string{}},
		cfg:        &config.CrawlerConfig{Host: host, RetryTimes: 0},
		logger:     zap.NewNop(),
		retryTimes: 0,
	}
	if _, err := ti.processGallery(ctx, 6000001, "aaaaaaaaaa", time.Now().UTC()); err != nil {
		t.Fatalf("TorrentImporter.processGallery failed: %v", err)
	}
	assertRow(6000001, intPtr(6000001), true, false)
	assertRow(6000002, intPtr(6000001), false, false)

	// 7. ReplacedMarker keeps the full 5-version chain consistent.
	_, err = db.Exec(ctx, `UPDATE gallery SET replaced = false WHERE gid = 4442606`)
	if err != nil {
		t.Fatal(err)
	}
	if err := NewReplacedMarker(zap.NewNop()).MarkReplaced(ctx); err != nil {
		t.Fatalf("MarkReplaced failed: %v", err)
	}
	assertRow(4442606, nil, true, false)
	assertRow(4444691, intPtr(4442606), false, false)

	// 8. A permanently deleted linked gallery (API payload error) must not freeze Sync cursor.
	broken := fixture[4444691]
	broken.ParentGid = 9999999
	broken.ParentKey = "deadbeef00"
	fixture[4444691] = broken
	_, err = db.Exec(ctx, `UPDATE public.sync_state SET cursor = 1798670000 WHERE host = $1 AND task = 'gallery'`, host)
	if err != nil {
		t.Fatal(err)
	}
	if err := newGC(0).Sync(ctx); err != nil {
		t.Fatalf("Sync should not fail on deleted linked gallery error: %v", err)
	}
	if err := db.QueryRow(ctx, `SELECT cursor FROM public.sync_state WHERE host = $1 AND task = 'gallery'`, host).Scan(&cursor); err != nil {
		t.Fatal(err)
	}
	if cursor <= 1798670000 {
		t.Fatalf("cursor did not advance when linked gallery had API error: %d", cursor)
	}
}
