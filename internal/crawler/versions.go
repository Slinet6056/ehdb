package crawler

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"go.uber.org/zap"

	"github.com/slinet/ehdb/internal/database"
)

type importOptions struct {
	force       bool
	missingOnly bool
	incremental bool
	byTorrent   bool
}

type importCounts struct {
	missing  int
	inserted int
}

func (c *GalleryCrawler) importGalleries(ctx context.Context, items []GalleryListItem, opts importOptions) (importCounts, error) {
	metadata, seeds, err := c.fetchMetadataForItems(ctx, items)
	if err != nil {
		return importCounts{}, err
	}
	if opts.incremental {
		if err := checkIncrementalMetadata(metadata, seeds); err != nil {
			return importCounts{}, err
		}
	}
	return NewImporter(c.logger).Import(ctx, metadata, opts)
}

// Walk both directions. current_gid can be the immediate successor, not the
// latest version. Even a locally known gallery can lead to a missing neighbor.
func (c *GalleryCrawler) fetchMetadataForItems(ctx context.Context, items []GalleryListItem) ([]database.GalleryMetadata, map[int]bool, error) {
	seen := make(map[int]bool, len(items))
	seeds := make(map[int]bool, len(items))
	queue := make([][2]any, 0, len(items))

	enqueueSeed := func(id, key string) error {
		gid, err := strconv.Atoi(id)
		if err != nil || gid <= 0 {
			return fmt.Errorf("invalid gallery ID %q", id)
		}
		if seen[gid] {
			seeds[gid] = true
			return nil
		}
		if key == "" {
			return fmt.Errorf("missing token for gallery %d", gid)
		}
		seen[gid] = true
		seeds[gid] = true
		queue = append(queue, [2]any{gid, key})
		return nil
	}

	for _, item := range items {
		if err := enqueueSeed(item.Gid, item.Token); err != nil {
			return nil, nil, err
		}
	}

	seedCount := len(queue)
	all := make([]database.GalleryMetadata, 0, seedCount)
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		n := min(25, len(queue))
		batch := queue[:n]
		queue = queue[n:]

		metadata, err := Retry(RetryConfig{
			MaxRetries:          c.retryTimes,
			Logger:              c.logger,
			TransientRetryTimes: c.cfg.TransientRetryTimes,
			WaitForIPUnban:      c.cfg.WaitForIPUnban,
		}, func() ([]database.GalleryMetadata, error) {
			return c.GetMetadatas(batch)
		})
		if err != nil {
			return nil, nil, fmt.Errorf("fetch metadata batch %d-%d: %w", len(all), len(all)+n, err)
		}

		for _, m := range metadata {
			if m.Error != "" {
				continue
			}
			for _, link := range []struct {
				gid int
				key string
			}{
				{int(m.ParentGid), m.ParentKey},
				{int(m.CurrentGid), m.CurrentKey},
				{int(m.FirstGid), m.FirstKey},
			} {
				if link.gid <= 0 || seen[link.gid] {
					continue
				}
				if link.key == "" {
					if c.logger != nil {
						c.logger.Warn("skipping version link without token",
							zap.Int("gid", m.Gid),
							zap.Int("linked_gid", link.gid),
						)
					}
					continue
				}
				seen[link.gid] = true
				queue = append(queue, [2]any{link.gid, link.key})
			}
		}

		all = append(all, metadata...)
		if len(queue) > 0 && c.cfg.APIDelaySeconds > 0 {
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(time.Duration(c.cfg.APIDelaySeconds) * time.Second):
			}
		}
	}

	if c.logger != nil {
		c.logger.Info("fetched gallery metadata",
			zap.Int("requested", seedCount),
			zap.Int("linked", max(0, len(all)-seedCount)),
		)
	}
	return all, seeds, nil
}
