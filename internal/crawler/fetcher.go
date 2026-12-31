package crawler

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/slinet/ehdb/internal/config"
	"go.uber.org/zap"
)

// Fetcher manually fetches specific galleries
type Fetcher struct {
	crawler *GalleryCrawler
	logger  *zap.Logger
}

// NewFetcher creates a new fetcher
func NewFetcher(cfg *config.CrawlerConfig, logger *zap.Logger) *Fetcher {
	crawler, _ := NewGalleryCrawler(cfg, logger)
	return &Fetcher{
		crawler: crawler,
		logger:  logger,
	}
}

// Fetch fetches specific galleries by gid/token pairs
func (f *Fetcher) Fetch(ctx context.Context, gidTokens []string) error {
	state := syncState{host: f.crawler.cfg.Host, task: "fetch"}
	return state.run(ctx, func() error { return f.fetch(ctx, gidTokens) })
}

func (f *Fetcher) fetch(ctx context.Context, gidTokens []string) error {
	f.logger.Info("starting fetch", zap.Int("count", len(gidTokens)))

	// Parse gid/token pairs
	var fetchList []GalleryListItem
	pattern := regexp.MustCompile(`(\d+)[/,_\s]([0-9a-f]{10})`)

	for _, item := range gidTokens {
		// Remove /g/ prefix if present
		item = strings.TrimPrefix(item, "/g/")
		item = strings.TrimPrefix(item, "g/")

		matches := pattern.FindStringSubmatch(item)
		if len(matches) >= 3 {
			fetchList = append(fetchList, GalleryListItem{Gid: matches[1], Token: matches[2]})
		} else {
			f.logger.Warn("invalid gid/token format", zap.String("item", item))
		}
	}

	if len(fetchList) == 0 {
		return fmt.Errorf("no valid gid/token pairs found")
	}

	f.logger.Debug("parsed gid/token pairs", zap.Int("count", len(fetchList)))

	_, err := f.crawler.importGalleries(ctx, fetchList, importOptions{force: true})
	return err
}
