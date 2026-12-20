package crawler

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"
)

var (
	// ErrAuthRequired indicates crawler request cannot access target resource due to invalid cookie or insufficient account permissions.
	ErrAuthRequired = errors.New("authentication required or insufficient permissions")
	ErrAbnormalPage = errors.New("abnormal page response")
)

// TransientError indicates a temporary upstream failure (e.g. HTTP 5xx or 429)
// that is likely to succeed on retry. It carries the originating status code and
// an optional server-suggested wait duration parsed from the Retry-After header.
type TransientError struct {
	StatusCode int
	RetryAfter time.Duration // zero when the server did not provide Retry-After
}

func (e *TransientError) Error() string {
	if e == nil {
		return "transient upstream error"
	}

	return fmt.Sprintf("unexpected status code: %d", e.StatusCode)
}

// asTransientError reports whether err (or anything it wraps) is a TransientError.
func asTransientError(err error) (*TransientError, bool) {
	if err == nil {
		return nil, false
	}

	var te *TransientError
	if errors.As(err, &te) {
		return te, true
	}

	return nil, false
}

// isTransientStatusCode reports whether an HTTP status code represents a
// temporary upstream condition worth retrying with backoff.
func isTransientStatusCode(status int) bool {
	switch status {
	case 429, // Too Many Requests
		500, // Internal Server Error
		502, // Bad Gateway
		503, // Service Unavailable
		504: // Gateway Timeout
		return true
	default:
		return false
	}
}

type PartialBackfillError struct {
	Cause           error
	ImportedCount   int
	DiscoveredCount int
	MissingCount    int
	ResumeStart     time.Time
	ResumeEnd       time.Time
}

func (e *PartialBackfillError) Error() string {
	if e == nil {
		return "partial backfill interrupted"
	}

	return fmt.Sprintf(
		"partial backfill interrupted after importing %d of %d missing galleries (%d discovered total); rerun overlapping window with -start %s -end %s: %v",
		e.ImportedCount,
		e.MissingCount,
		e.DiscoveredCount,
		e.ResumeStart.UTC().Format(time.RFC3339),
		e.ResumeEnd.UTC().Format(time.RFC3339),
		e.Cause,
	)
}

func (e *PartialBackfillError) Unwrap() error {
	if e == nil {
		return nil
	}

	return e.Cause
}

var (
	temporaryBanPattern    = regexp.MustCompile(`(?is)(?:(?:your|this)\s+ip address[^<\r\n]*?|has been\s+)?temporarily banned.*?ban expires in [^<\r\n]+`)
	titleTagPattern        = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	whitespacePattern      = regexp.MustCompile(`\s+`)
	trackerPasskeyPattern  = regexp.MustCompile(`(?i)(https?://[^/\s"'<>]*ehtracker\.org/\d+/)([0-9a-f]{16,})(/announce)`)
	sensitiveQueryPattern  = regexp.MustCompile(`(?i)([?&](?:p|key|passkey|ipb_pass_hash|igneous|sk)=)([^&"'\s<>]+)`)
	sensitiveCookiePattern = regexp.MustCompile(`(?i)(ipb_member_id|ipb_pass_hash|igneous|sk)=([^;\s"'<>]+)`)
)

func extractTemporaryBanMessage(content string) (string, bool) {
	if content == "" {
		return "", false
	}

	match := temporaryBanPattern.FindString(content)
	if match == "" {
		return "", false
	}

	return strings.TrimSpace(whitespacePattern.ReplaceAllString(match, " ")), true
}

func isTemporaryBanBody(body []byte) bool {
	if len(body) == 0 {
		return false
	}

	if _, ok := extractTemporaryBanMessage(string(body)); ok {
		return true
	}

	lowerContent := strings.ToLower(string(body))
	return strings.Contains(lowerContent, "your ip address has been temporarily banned") ||
		strings.Contains(lowerContent, "this ip address has been temporarily banned") ||
		strings.Contains(lowerContent, "ban expires in")
}

func isTemporaryBanError(err error) bool {
	if err == nil {
		return false
	}

	_, ok := extractTemporaryBanMessage(err.Error())
	return ok
}

func isAuthFailureBody(body []byte) (string, bool) {
	content := strings.ToLower(string(body))

	markers := []string{
		"please stand by while we redirect you",
		"if you are not redirected within a few seconds",
		"your browser does not support inline frames",
		"you do not have sufficient privileges to access this page",
		"this page requires you to log on",
		"sad panda",
		"sadpanda",
	}

	for _, marker := range markers {
		if strings.Contains(content, marker) {
			return marker, true
		}
	}

	return "", false
}

func extractHTMLTitle(content string) (string, bool) {
	match := titleTagPattern.FindStringSubmatch(content)
	if len(match) < 2 {
		return "", false
	}

	title := strings.TrimSpace(whitespacePattern.ReplaceAllString(match[1], " "))
	return title, true
}

func hasNormalEHPageStructure(lowerContent string) bool {
	return strings.Contains(lowerContent, "/announce") ||
		strings.Contains(lowerContent, "gallerytorrents.php") ||
		strings.Contains(lowerContent, "searchnav") ||
		strings.Contains(lowerContent, "nexturl=") ||
		strings.Contains(lowerContent, "class=\"itg") ||
		strings.Contains(lowerContent, "class=\"gl1t") ||
		strings.Contains(lowerContent, "class=\"gl3t") ||
		strings.Contains(lowerContent, "posted_") ||
		strings.Contains(lowerContent, "id=\"torrentinfo\"") ||
		strings.Contains(lowerContent, "no torrents have been added")
}

func abnormalGalleryListPageReason(body []byte) (string, bool) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "received blank gallery list page", true
	}

	if reason, ok := suspectedAbnormalWebPageReason(body); ok {
		return reason, true
	}

	lowerContent := strings.ToLower(trimmed)
	hasGalleryListStructure := strings.Contains(lowerContent, "searchnav") ||
		strings.Contains(lowerContent, "nexturl=") ||
		strings.Contains(lowerContent, "class=\"itg") ||
		strings.Contains(lowerContent, "class=\"gl1t") ||
		strings.Contains(lowerContent, "class=\"gl3t") ||
		strings.Contains(lowerContent, "posted_")

	if !hasGalleryListStructure {
		return "missing expected gallery list structure", true
	}

	return "", false
}

func isEHPageTitle(lowerTitle string) bool {
	return strings.HasSuffix(lowerTitle, "- exhentai.org") ||
		strings.HasSuffix(lowerTitle, "- e-hentai.org") ||
		strings.HasSuffix(lowerTitle, "- e-hentai galleries") ||
		lowerTitle == "e-hentai galleries" ||
		lowerTitle == "exhentai.org"
}

func suspectedAbnormalWebPageReason(body []byte) (string, bool) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "received blank page", true
	}

	if match, ok := extractTemporaryBanMessage(trimmed); ok {
		return match, true
	}

	lowerContent := strings.ToLower(trimmed)
	unambiguousMarkers := []string{
		"your ip address has been temporarily banned",
		"this ip address has been temporarily banned",
		"ban expires in",
		"checking your browser before accessing",
		"cf-browser-verification",
		"cf_chl_opt",
		"ddos-guard",
	}

	for _, marker := range unambiguousMarkers {
		if strings.Contains(lowerContent, marker) {
			return marker, true
		}
	}

	if hasNormalEHPageStructure(lowerContent) {
		return "", false
	}

	challengeTitleMarkers := []string{
		"attention required",
		"just a moment",
		"captcha",
		"access denied",
	}

	if title, hasTitle := extractHTMLTitle(trimmed); hasTitle {
		lowerTitle := strings.ToLower(title)
		if isEHPageTitle(lowerTitle) {
			return "", false
		}
		for _, marker := range challengeTitleMarkers {
			if strings.Contains(lowerTitle, marker) {
				return marker, true
			}
		}
		return "", false
	}

	for _, marker := range challengeTitleMarkers {
		if strings.Contains(lowerContent, marker) {
			return marker, true
		}
	}

	return "", false
}

func sanitizePageText(s string) string {
	s = trackerPasskeyPattern.ReplaceAllString(s, "${1}[REDACTED]${3}")
	s = sensitiveQueryPattern.ReplaceAllString(s, "${1}[REDACTED]")
	s = sensitiveCookiePattern.ReplaceAllString(s, "${1}=[REDACTED]")
	return strings.TrimSpace(whitespacePattern.ReplaceAllString(s, " "))
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}

	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

func abnormalPageSnippet(body []byte, reason string) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}

	const contextBytes = 80
	const maxSnippetRunes = 240

	start, end := 0, len(trimmed)
	if reason != "" {
		lowerTrimmed := strings.ToLower(trimmed)
		if idx := strings.Index(lowerTrimmed, strings.ToLower(reason)); idx >= 0 && idx < len(trimmed) {
			start = idx - contextBytes
			if start < 0 {
				start = 0
			}
			end = idx + len(reason) + contextBytes
			if end > len(trimmed) {
				end = len(trimmed)
			}
		} else if end > maxSnippetRunes*2 {
			end = maxSnippetRunes * 2
		}
	} else if end > maxSnippetRunes*2 {
		end = maxSnippetRunes * 2
	}

	for start > 0 && !utf8.RuneStart(trimmed[start]) {
		start--
	}
	for end < len(trimmed) && !utf8.RuneStart(trimmed[end]) {
		end++
	}

	return truncateRunes(sanitizePageText(trimmed[start:end]), maxSnippetRunes)
}

func logAbnormalPageDiagnostics(logger *zap.Logger, pageType, targetURL, reason string, body []byte) {
	if logger == nil {
		return
	}

	title, _ := extractHTMLTitle(string(body))
	title = truncateRunes(sanitizePageText(title), 120)
	snippet := abnormalPageSnippet(body, reason)

	logger.Warn("abnormal page response detected",
		zap.String("page_type", pageType),
		zap.String("url", sanitizePageText(targetURL)),
		zap.String("reason", reason),
		zap.Int("body_bytes", len(body)),
		zap.String("title", title),
		zap.String("snippet", snippet),
	)
}

func abnormalTorrentListPageReason(body []byte) (string, bool) {
	if reason, ok := suspectedAbnormalWebPageReason(body); ok {
		return reason, true
	}

	lowerContent := strings.ToLower(strings.TrimSpace(string(body)))
	hasTorrentListStructure := strings.Contains(lowerContent, "gallerytorrents.php?gid=") ||
		strings.Contains(lowerContent, "gtid=")

	if !hasTorrentListStructure {
		return "missing expected torrent list structure", true
	}

	return "", false
}
