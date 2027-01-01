package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/slinet/ehdb/internal/config"
	"github.com/slinet/ehdb/internal/database"
)

// Run against an empty disposable database, e.g.
// docker run --rm -e POSTGRES_DB=ehdb_sync_test -e POSTGRES_PASSWORD=test -p 127.0.0.1:55432:5432 postgres:17
// EHDB_TEST_POSTGRES_PORT=55432 go test ./internal/crawler -run '^TestSyncState$' -count=1
func TestSyncState(t *testing.T) {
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
		DO $$ BEGIN
			IF to_regclass('public.sync_state') IS NOT NULL THEN
				RAISE EXCEPTION 'expected an empty test database';
			END IF;
		END $$;
		CREATE TABLE gallery (posted timestamptz, bytorrent boolean);
		CREATE TABLE torrent (id int);
		INSERT INTO gallery VALUES (to_timestamp(1234), false), (to_timestamp(9000), true);
		INSERT INTO torrent VALUES (3000)`)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if _, err := db.Exec(ctx, "DROP TABLE IF EXISTS public.sync_state, gallery, torrent"); err != nil {
			t.Error(err)
		}
	}()

	const host = "example.org"
	check := func(task, status string, cursor int64) time.Time {
		t.Helper()
		var gotStatus string
		var gotCursor int64
		var success time.Time
		err := db.QueryRow(ctx, `
			SELECT status, COALESCE(cursor, -1), COALESCE(last_success_at, to_timestamp(0))
			FROM public.sync_state WHERE host = $1 AND task = $2`, host, task).Scan(&gotStatus, &gotCursor, &success)
		if err != nil || gotStatus != status || gotCursor != cursor {
			t.Fatalf("%s: got %q cursor %d, want %q cursor %d, err %v", task, gotStatus, gotCursor, status, cursor, err)
		}
		return success
	}
	attemptFile := t.TempDir() + "/attempt.json"
	t.Setenv("EHDB_SYNC_ATTEMPT_FILE", attemptFile)
	manual := syncState{host: host, task: "fetch"}
	if err := manual.run(ctx, func() error {
		_, err := db.Exec(ctx, "INSERT INTO gallery VALUES (now(), false); INSERT INTO torrent VALUES (9000)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	check("fetch", "success", -1)
	check(taskTorrent, "pending", 1000)

	torrent := syncState{host: host, task: taskTorrent}
	failure := errors.New("interrupted after partial write")
	err = torrent.run(ctx, func() error {
		torrent.cursor = 4000
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("lost sync failure: %v", err)
	}
	if check(taskTorrent, "failed", 1000).Unix() != 0 {
		t.Fatal("failed first run recorded a success")
	}

	gallery := syncState{host: host, task: taskGallery}
	if err := gallery.run(ctx, func() error {
		check(taskGallery, "running", 1200)
		gallery.cursor = 1800
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	last := check(taskGallery, "success", 1800)
	if last.Unix() == 0 {
		t.Fatal("missing last success")
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	err = gallery.run(cancelCtx, func() error {
		gallery.cursor = 2400
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || !last.Equal(check(taskGallery, "failed", 1800)) {
		t.Fatalf("cancellation did not preserve last successful sync: %v", err)
	}

	// A slower run finishing last must not overwrite a newer run.
	other := syncState{host: host, task: taskGallery}
	if err := gallery.run(ctx, func() error {
		gallery.cursor = 3600
		return other.run(ctx, func() error {
			other.cursor = 2100
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	// The cleanup step must identify the most recently started attempt exactly.
	data, err := os.ReadFile(attemptFile)
	if err != nil {
		t.Fatal(err)
	}
	var attempt struct {
		Host      string
		Task      string
		StartedAt time.Time `json:"started_at"`
	}
	if err := json.Unmarshal(data, &attempt); err != nil {
		t.Fatal(err)
	}
	if attempt.Host != host || attempt.Task != taskGallery || !attempt.StartedAt.Equal(other.startedAt) {
		t.Fatalf("unexpected cleanup identity: %s", data)
	}
	check(taskGallery, "success", 2100)
	check(taskTorrent, "failed", 1000)
}
