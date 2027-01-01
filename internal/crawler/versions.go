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
	metadata, err := c.fetchMetadataForItems(ctx, items, opts.missingOnly)
	if err != nil {
		return importCounts{}, err
	}
	if len(metadata) == 0 {
		return importCounts{}, nil
	}
	if opts.incremental {
		if err := checkIncrementalMetadata(metadata); err != nil {
			return importCounts{}, err
		}
	}
	return NewImporter(c.logger).Import(ctx, metadata, opts)
}

// Only request explicit inputs. Version links describe relationships, not work to enqueue.
func (c *GalleryCrawler) fetchMetadataForItems(ctx context.Context, items []GalleryListItem, missingOnly bool) ([]database.GalleryMetadata, error) {
	tokens := make(map[int]string, len(items))
	gids := make([]int, 0, len(items))
	for _, item := range items {
		gid, err := strconv.Atoi(item.Gid)
		if err != nil || gid <= 0 {
			return nil, fmt.Errorf("invalid gallery ID %q", item.Gid)
		}
		if tokens[gid] != "" {
			continue
		}
		if item.Token == "" {
			return nil, fmt.Errorf("missing token for gallery %d", gid)
		}
		tokens[gid] = item.Token
		gids = append(gids, gid)
	}
	if missingOnly {
		existing, err := getExistingGalleryIDs(ctx, gids)
		if err != nil {
			return nil, fmt.Errorf("filter existing galleries: %w", err)
		}
		for _, gid := range existing {
			delete(tokens, gid)
		}
		c.logger.Info("filtered backfill galleries", zap.Int("existing", len(existing)), zap.Int("missing", len(tokens)))
	}
	queue := make([][2]any, 0, len(tokens))
	for _, gid := range gids {
		if token, ok := tokens[gid]; ok {
			queue = append(queue, [2]any{gid, token})
		}
	}
	all := make([]database.GalleryMetadata, 0, len(queue))
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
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
			return nil, fmt.Errorf("fetch metadata batch %d-%d: %w", len(all), len(all)+n, err)
		}

		all = append(all, metadata...)
		if len(queue) > 0 && c.cfg.APIDelaySeconds > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(c.cfg.APIDelaySeconds) * time.Second):
			}
		}
	}

	if c.logger != nil {
		c.logger.Info("fetched gallery metadata",
			zap.Int("requested", len(all)),
		)
	}
	return all, nil
}
