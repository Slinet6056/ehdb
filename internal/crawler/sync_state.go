package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/slinet/ehdb/internal/database"
)

const (
	taskGallery       = "gallery"
	taskTorrent       = "torrent"
	taskTorrentManual = "torrent-manual"
	// A legacy dump may include torrents newer than its last complete list scan.
	torrentBootstrapIDs = 2000
)

// Only gallery (UTC Unix seconds) and torrent (list ID) own a cursor.
// Maintenance runs have independent status and never move either cursor.
type syncState struct {
	host      string
	task      string
	cursor    int64
	startedAt time.Time
}

func (s *syncState) start(ctx context.Context) error {
	pool := database.GetPool()
	if _, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS public.sync_state (
			host TEXT NOT NULL,
			task TEXT NOT NULL,
			cursor BIGINT CHECK (cursor >= 0),
			status TEXT NOT NULL DEFAULT 'pending'
				CHECK (status IN ('pending', 'running', 'success', 'failed')),
			started_at TIMESTAMPTZ,
			finished_at TIMESTAMPTZ,
			last_success_at TIMESTAMPTZ,
			PRIMARY KEY (host, task)
		)`); err != nil {
		return fmt.Errorf("ensure sync state: %w", err)
	}

	// Freeze both starting points before even a manual import can change the
	// database maxima. Restored public dumps intentionally have no state.
	if s.host != "" {
		if _, err := pool.Exec(ctx, `
			INSERT INTO public.sync_state (host, task, cursor)
			SELECT $1::text, $2::text, COALESCE((
				SELECT EXTRACT(EPOCH FROM posted)::bigint / 60 * 60
				FROM gallery WHERE bytorrent = false ORDER BY posted DESC LIMIT 1
			), 0)
			WHERE NOT EXISTS (SELECT 1 FROM public.sync_state WHERE host = $1 AND task = $2)
			UNION ALL
			SELECT $1, $3::text, GREATEST(COALESCE((SELECT MAX(id) FROM torrent), 0) - $4, 0)
			WHERE NOT EXISTS (SELECT 1 FROM public.sync_state WHERE host = $1 AND task = $3)
			ON CONFLICT (host, task) DO NOTHING`, s.host, taskGallery, taskTorrent, torrentBootstrapIDs); err != nil {
			return fmt.Errorf("initialize sync cursors: %w", err)
		}
	}

	return pool.QueryRow(ctx, `
		INSERT INTO public.sync_state (host, task, status, started_at)
		VALUES ($1, $2, 'running', clock_timestamp())
		ON CONFLICT (host, task) DO UPDATE
		SET status = 'running', started_at = EXCLUDED.started_at, finished_at = NULL
		RETURNING COALESCE(cursor, 0), started_at`, s.host, s.task).Scan(&s.cursor, &s.startedAt)
}

// The runner can finish this exact attempt if it has to terminate the CLI.
func (s *syncState) writeAttempt() error {
	path := os.Getenv("EHDB_SYNC_ATTEMPT_FILE")
	if path == "" {
		return nil
	}
	data, err := json.Marshal(struct {
		Host      string    `json:"host"`
		Task      string    `json:"task"`
		StartedAt time.Time `json:"started_at"`
	}{s.host, s.task, s.startedAt})
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

func (s *syncState) run(ctx context.Context, work func() error) error {
	if err := s.start(ctx); err != nil {
		return fmt.Errorf("start %s: %w", s.task, err)
	}
	err := s.writeAttempt()
	if err != nil {
		err = fmt.Errorf("record %s attempt: %w", s.task, err)
	} else {
		err = work()
	}
	if err == nil {
		err = ctx.Err()
	}
	status := "success"
	if err != nil {
		status = "failed"
	}

	// Record cancellation too. A late completion must not overwrite a newer run.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, saveErr := database.GetPool().Exec(finishCtx, `
		UPDATE public.sync_state SET
			status = $4, finished_at = now(),
			last_success_at = CASE WHEN $4 = 'success' THEN now() ELSE last_success_at END,
			cursor = CASE WHEN $4 = 'success' AND cursor IS NOT NULL
				THEN GREATEST(cursor, $5) ELSE cursor END
		WHERE host = $1 AND task = $2 AND started_at = $3 AND status = 'running'`,
		s.host, s.task, s.startedAt, status, s.cursor)
	if saveErr != nil {
		return errors.Join(err, fmt.Errorf("finish %s: %w", s.task, saveErr))
	}
	return err
}
