package crawler

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/slinet/ehdb/internal/database"
	"github.com/slinet/ehdb/pkg/utils"
)

// Importer imports gallery data to database
type Importer struct {
	logger *zap.Logger
}

type existingGallery struct {
	posted    int64
	rootGid   *int
	replaced  bool
	byTorrent bool
}

// NewImporter creates a new importer
func NewImporter(logger *zap.Logger) *Importer {
	return &Importer{logger: logger}
}

// Incremental jobs must keep their cursors if any listed item failed.
func checkIncrementalMetadata(items []database.GalleryMetadata) error {
	for _, item := range items {
		if item.Error != "" {
			return fmt.Errorf("gallery %d metadata: %s", item.Gid, item.Error)
		}
	}
	return nil
}

func versionFields(metadata database.GalleryMetadata) (*int, bool) {
	var rootGid *int
	if metadata.FirstGid > 0 {
		v := int(metadata.FirstGid)
		rootGid = &v
	} else if metadata.ParentGid > 0 {
		v := int(metadata.ParentGid)
		rootGid = &v
	}
	replaced := metadata.CurrentGid > 0 && int(metadata.CurrentGid) != metadata.Gid
	return rootGid, replaced
}

func needsVersionStateUpdate(existing existingGallery, rootGid *int, replaced bool) bool {
	if existing.replaced != replaced {
		return true
	}
	if rootGid != nil && (existing.rootGid == nil || *existing.rootGid != *rootGid) {
		return true
	}
	return false
}

// Import imports gallery metadata to database
func (imp *Importer) Import(ctx context.Context, metadataList []database.GalleryMetadata, opts importOptions) (importCounts, error) {
	imp.logger.Info("starting data import", zap.Int("count", len(metadataList)))

	var counts importCounts
	imported := 0
	failed := 0

	// Load only existing galleries referenced by this batch
	existingGalleries, err := imp.loadGalleries(ctx, metadataList)
	if err != nil {
		return counts, fmt.Errorf("load galleries: %w", err)
	}

	for idx, metadata := range metadataList {
		if metadata.Error != "" {
			imp.logger.Warn("metadata has error, skipping", zap.Int("gid", metadata.Gid), zap.String("error", metadata.Error))
			continue
		}

		// Normalize tags
		var normalizedTags []string
		for _, tag := range metadata.Tags {
			normalizedTags = append(normalizedTags, utils.NormalizeTag(tag))
		}

		// Parse posted time (format: "1609459200" Unix timestamp string)
		postedInt, err := strconv.ParseInt(metadata.Posted, 10, 64)
		if err != nil {
			imp.logger.Error("failed to parse posted time", zap.Int("gid", metadata.Gid), zap.Error(err))
			failed++
			continue
		}
		posted := time.Unix(postedInt, 0).UTC()

		// Parse numeric fields
		filecount, _ := strconv.Atoi(metadata.Filecount)
		rating, _ := strconv.ParseFloat(metadata.Rating, 64)
		torrentcount, _ := strconv.Atoi(metadata.Torrentcount)
		rootGid, replaced := versionFields(metadata)

		// Check if gallery exists
		existing, exists := existingGalleries[metadata.Gid]

		if !exists {
			counts.missing++

			// Insert new gallery
			imp.logger.Debug("inserting new gallery", zap.Int("gid", metadata.Gid))

			err := imp.insertGallery(ctx, metadata, posted, filecount, rating, torrentcount, normalizedTags, rootGid, replaced, opts.byTorrent)
			if err != nil {
				imp.logger.Error("failed to insert gallery", zap.Int("gid", metadata.Gid), zap.Error(err))
				failed++
				continue
			}

			existingGalleries[metadata.Gid] = existingGallery{
				posted:    postedInt,
				rootGid:   rootGid,
				replaced:  replaced,
				byTorrent: opts.byTorrent,
			}
			counts.inserted++
			imported++
		} else if !opts.missingOnly && (opts.force || postedInt > existing.posted || (!opts.byTorrent && existing.byTorrent)) {
			// Update existing gallery
			imp.logger.Debug("updating existing gallery", zap.Int("gid", metadata.Gid))

			err := imp.updateGallery(ctx, metadata, posted, filecount, rating, torrentcount, normalizedTags, rootGid, replaced, opts.byTorrent)
			if err != nil {
				imp.logger.Error("failed to update gallery", zap.Int("gid", metadata.Gid), zap.Error(err))
				failed++
				continue
			}

			effectiveRoot := existing.rootGid
			if rootGid != nil {
				effectiveRoot = rootGid
			}
			effectiveByTorrent := false
			if opts.byTorrent {
				effectiveByTorrent = existing.byTorrent
			}
			existingGalleries[metadata.Gid] = existingGallery{
				posted:    postedInt,
				rootGid:   effectiveRoot,
				replaced:  replaced,
				byTorrent: effectiveByTorrent,
			}
			imported++
		} else if needsVersionStateUpdate(existing, rootGid, replaced) {
			imp.logger.Debug("updating gallery version state", zap.Int("gid", metadata.Gid))

			if err := imp.updateGalleryVersionState(ctx, metadata.Gid, rootGid, replaced); err != nil {
				imp.logger.Error("failed to update gallery version state", zap.Int("gid", metadata.Gid), zap.Error(err))
				failed++
				continue
			}

			effectiveRoot := existing.rootGid
			if rootGid != nil {
				effectiveRoot = rootGid
			}
			existing.rootGid = effectiveRoot
			existing.replaced = replaced
			existingGalleries[metadata.Gid] = existing
			imported++
		}

		if (idx+1)%1000 == 0 {
			imp.logger.Info("import progress", zap.Int("processed", idx+1), zap.Int("imported", imported))
		}
	}

	// Mark known predecessors locally, even if intermediate versions were never crawled.
	if failed == 0 {
		if err := markPredecessors(ctx, metadataList); err != nil {
			return counts, fmt.Errorf("mark previous versions: %w", err)
		}
	}

	imp.logger.Info("import completed", zap.Int("imported", imported))

	// Refresh statistics if data was imported
	if imported > 0 {
		imp.logger.Debug("refreshing statistics views")
		if err := imp.refreshStats(ctx); err != nil {
			return counts, err
		}
	}

	if failed > 0 {
		return counts, fmt.Errorf("failed to import %d galleries", failed)
	}
	return counts, nil
}

// loadGalleries loads existing galleries for the requested metadata batch
func (imp *Importer) loadGalleries(ctx context.Context, metadataList []database.GalleryMetadata) (map[int]existingGallery, error) {
	galleries := make(map[int]existingGallery, len(metadataList))
	if len(metadataList) == 0 {
		return galleries, nil
	}

	gids := make([]int, 0, len(metadataList))
	seen := make(map[int]struct{}, len(metadataList))
	for _, m := range metadataList {
		if m.Error != "" || m.Gid <= 0 {
			continue
		}
		if _, ok := seen[m.Gid]; ok {
			continue
		}
		seen[m.Gid] = struct{}{}
		gids = append(gids, m.Gid)
	}
	if len(gids) == 0 {
		return galleries, nil
	}

	pool := database.GetPool()
	const batchSize = 1000
	query := `
		SELECT gid, EXTRACT(EPOCH FROM posted)::bigint, root_gid, replaced, bytorrent
		FROM gallery
		WHERE gid = ANY($1)
	`

	for start := 0; start < len(gids); start += batchSize {
		end := min(start+batchSize, len(gids))
		batch := gids[start:end]

		imp.logger.Debug("executing query",
			zap.String("sql", utils.FormatSQL(query)),
			zap.Int("count", len(batch)),
		)
		rows, err := pool.Query(ctx, query, batch)
		if err != nil {
			return nil, err
		}

		for rows.Next() {
			var gid int
			var existing existingGallery
			if err := rows.Scan(&gid, &existing.posted, &existing.rootGid, &existing.replaced, &existing.byTorrent); err != nil {
				rows.Close()
				return nil, err
			}
			galleries[gid] = existing
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	return galleries, nil
}

// insertGallery inserts a new gallery
func (imp *Importer) insertGallery(ctx context.Context, metadata database.GalleryMetadata, posted time.Time, filecount int, rating float64, torrentcount int, tags []string, rootGid *int, replaced bool, byTorrent bool) error {
	pool := database.GetPool()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// Convert tags to JSONB array
	tagsJSON, err := tagsToJSON(tags)
	if err != nil {
		return fmt.Errorf("convert tags to JSON: %w", err)
	}

	if err := imp.upsertTags(ctx, tx, tags); err != nil {
		return err
	}

	query := `
		INSERT INTO gallery (
			gid, token, archiver_key, title, title_jpn, category, thumb, uploader,
			posted, filecount, filesize, expunged, replaced, rating, torrentcount,
			root_gid, bytorrent, tags
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18
		)
	`

	imp.logger.Debug("executing insert query",
		zap.String("sql", utils.FormatSQL(query,
			metadata.Gid,
			metadata.Token,
			metadata.ArchiverKey,
			metadata.Title,
			metadata.TitleJpn,
			metadata.Category,
			metadata.Thumb,
			metadata.Uploader,
			posted,
			filecount,
			metadata.Filesize,
			metadata.Expunged,
			replaced,
			rating,
			torrentcount,
			rootGid,
			byTorrent,
			tagsJSON,
		)),
	)

	_, err = tx.Exec(ctx, query,
		metadata.Gid,
		metadata.Token,
		metadata.ArchiverKey,
		metadata.Title,
		metadata.TitleJpn,
		metadata.Category,
		metadata.Thumb,
		metadata.Uploader,
		posted,
		filecount,
		metadata.Filesize,
		metadata.Expunged,
		replaced,
		rating,
		torrentcount,
		rootGid,
		byTorrent,
		tagsJSON,
	)
	if err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

// updateGallery updates an existing gallery
func (imp *Importer) updateGallery(ctx context.Context, metadata database.GalleryMetadata, posted time.Time, filecount int, rating float64, torrentcount int, tags []string, rootGid *int, replaced bool, byTorrent bool) error {
	pool := database.GetPool()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// Convert tags to JSONB array
	tagsJSON, err := tagsToJSON(tags)
	if err != nil {
		return fmt.Errorf("convert tags to JSON: %w", err)
	}

	if err := imp.upsertTags(ctx, tx, tags); err != nil {
		return err
	}

	query := `
		UPDATE gallery SET
			token = $2,
			archiver_key = $3,
			title = $4,
			title_jpn = $5,
			category = $6,
			thumb = $7,
			uploader = $8,
			posted = $9,
			filecount = $10,
			filesize = $11,
			expunged = $12,
			replaced = $13,
			rating = $14,
			torrentcount = $15,
			root_gid = COALESCE($16::integer, root_gid),
			bytorrent = CASE WHEN $17::boolean THEN bytorrent ELSE false END,
			tags = $18
		WHERE gid = $1
	`

	imp.logger.Debug("executing update query",
		zap.String("sql", utils.FormatSQL(query,
			metadata.Gid,
			metadata.Token,
			metadata.ArchiverKey,
			metadata.Title,
			metadata.TitleJpn,
			metadata.Category,
			metadata.Thumb,
			metadata.Uploader,
			posted,
			filecount,
			metadata.Filesize,
			metadata.Expunged,
			replaced,
			rating,
			torrentcount,
			rootGid,
			byTorrent,
			tagsJSON,
		)),
	)

	_, err = tx.Exec(ctx, query,
		metadata.Gid,
		metadata.Token,
		metadata.ArchiverKey,
		metadata.Title,
		metadata.TitleJpn,
		metadata.Category,
		metadata.Thumb,
		metadata.Uploader,
		posted,
		filecount,
		metadata.Filesize,
		metadata.Expunged,
		replaced,
		rating,
		torrentcount,
		rootGid,
		byTorrent,
		tagsJSON,
	)
	if err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

func (imp *Importer) updateGalleryVersionState(ctx context.Context, gid int, rootGid *int, replaced bool) error {
	pool := database.GetPool()
	query := `
		UPDATE gallery
		SET root_gid = COALESCE($2::integer, root_gid),
		    replaced = $3
		WHERE gid = $1
	`

	imp.logger.Debug("executing version state update query",
		zap.String("sql", utils.FormatSQL(query, gid, rootGid, replaced)),
	)

	_, err := pool.Exec(ctx, query, gid, rootGid, replaced)
	return err
}

func (imp *Importer) upsertTags(ctx context.Context, tx pgx.Tx, tags []string) error {
	preparedTags := prepareTagsForUpsert(tags)
	if len(preparedTags) == 0 {
		return nil
	}

	query := `
		INSERT INTO tag (name)
		SELECT DISTINCT tag_name
		FROM unnest($1::text[]) AS input(tag_name)
		WHERE tag_name <> ''
		ON CONFLICT (name) DO NOTHING
	`

	imp.logger.Debug("executing tag upsert query",
		zap.String("sql", utils.FormatSQL(query, preparedTags)),
		zap.Int("tag_count", len(preparedTags)),
	)

	if _, err := tx.Exec(ctx, query, preparedTags); err != nil {
		return fmt.Errorf("upsert tags: %w", err)
	}

	return nil
}

// refreshStats refreshes statistics materialized views
func (imp *Importer) refreshStats(ctx context.Context) error {
	pool := database.GetPool()

	query := "SELECT refresh_all_stats(false)"
	imp.logger.Debug("executing stats refresh",
		zap.String("sql", utils.FormatSQL(query)),
	)
	_, err := pool.Exec(ctx, query)
	if err != nil {
		return fmt.Errorf("refresh stats: %w", err)
	}

	return nil
}

// tagsToJSON converts tag array to JSON string
func tagsToJSON(tags []string) (string, error) {
	if len(tags) == 0 {
		return "[]", nil
	}

	result := "["
	for i, tag := range tags {
		if i > 0 {
			result += ","
		}
		result += fmt.Sprintf(`"%s"`, tag)
	}
	result += "]"

	return result, nil
}

func prepareTagsForUpsert(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}

	uniqueTags := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		if tag == "" {
			continue
		}
		uniqueTags[tag] = struct{}{}
	}

	preparedTags := make([]string, 0, len(uniqueTags))
	for tag := range uniqueTags {
		preparedTags = append(preparedTags, tag)
	}

	sort.Strings(preparedTags)

	return preparedTags
}

// A gallery can be an unlinked direct parent or already grouped under the first GID.
func markPredecessors(ctx context.Context, items []database.GalleryMetadata) error {
	var roots, parents, gids []int
	for _, item := range items {
		root, _ := versionFields(item)
		if item.Error != "" || root == nil {
			continue
		}
		roots = append(roots, *root)
		parents = append(parents, int(item.ParentGid))
		gids = append(gids, item.Gid)
	}
	if len(gids) == 0 {
		return nil
	}
	_, err := database.GetPool().Exec(ctx, `
		UPDATE gallery g SET replaced = true
		FROM unnest($1::int[], $2::int[], $3::int[]) AS v(root, parent, gid)
		WHERE NOT g.replaced AND g.gid < v.gid
		  AND (COALESCE(g.root_gid, g.gid) = v.root OR g.gid = v.parent)
	`, roots, parents, gids)
	return err
}
