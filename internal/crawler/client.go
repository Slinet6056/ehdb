package crawler

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slinet/ehdb/internal/config"
	"golang.org/x/net/proxy"
)

// Client is an HTTP client with proxy and cookie support
type Client struct {
	httpClient  *http.Client
	host        string
	cookiesPath string

	flareSolverrEnabled bool
	flareSolverrURL     string

	mu      sync.RWMutex
	cookies map[string]string
}

// NewClient creates a new crawler client
func NewClient(cfg *config.CrawlerConfig) (*Client, error) {
	cookiesPath := resolveCookiesFilePath(cfg.ConfigDir)

	fileCookies, err := loadCookiesFromFile(cookiesPath)
	if err != nil {
		return nil, fmt.Errorf("load cookies: %w", err)
	}

	client := &Client{
		host:                cfg.Host,
		cookiesPath:         cookiesPath,
		cookies:             mergeCookies(parseCookieHeader(cfg.Cookies), fileCookies),
		flareSolverrEnabled: cfg.FlareSolverrEnabled,
		flareSolverrURL:     cfg.FlareSolverrURL,
	}

	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: false,
		},
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
	}

	// Setup proxy if configured
	if cfg.Proxy != "" {
		proxyURL, err := url.Parse(cfg.Proxy)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy URL: %w", err)
		}

		if proxyURL.Scheme == "socks5" {
			// SOCKS5 proxy
			dialer, err := proxy.SOCKS5("tcp", proxyURL.Host, nil, proxy.Direct)
			if err != nil {
				return nil, fmt.Errorf("failed to create SOCKS5 dialer: %w", err)
			}
			transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				return dialer.Dial(network, address)
			}
		} else {
			// HTTP/HTTPS proxy
			transport.Proxy = http.ProxyURL(proxyURL)
		}
	}

	client.httpClient = &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
	}

	return client, nil
}

func parseCookieHeader(raw string) map[string]string {
	cookies := make(map[string]string)

	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		name, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}

		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		if name == "" || value == "" {
			continue
		}

		cookies[name] = value
	}

	return cookies
}

func buildCookieHeader(cookies map[string]string) string {
	if len(cookies) == 0 {
		return ""
	}

	keys := make([]string, 0, len(cookies))
	for name, value := range cookies {
		if name == "" || value == "" {
			continue
		}
		keys = append(keys, name)
	}

	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+cookies[key])
	}

	return strings.Join(parts, "; ")
}

func (c *Client) cookieHeader() string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return buildCookieHeader(c.cookies)
}

func (c *Client) cookieValue(name string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	value, ok := c.cookies[name]
	return value, ok
}

func (c *Client) cookiesWithResponse(resp *http.Response) map[string]string {
	c.mu.RLock()
	cookies := normalizeCookies(c.cookies)
	c.mu.RUnlock()

	if resp == nil {
		return cookies
	}

	for _, cookie := range resp.Cookies() {
		if cookie.Name == "" {
			continue
		}

		if cookie.Value == "" || cookie.MaxAge < 0 || (!cookie.Expires.IsZero() && cookie.Expires.Before(time.Now())) {
			delete(cookies, cookie.Name)
			continue
		}

		cookies[cookie.Name] = cookie.Value
	}

	return cookies
}

func (c *Client) updateCookies(resp *http.Response) error {
	if resp == nil {
		return c.persistCookiesSnapshotIfMissing()
	}

	responseCookies := resp.Cookies()
	if len(responseCookies) == 0 {
		return c.persistCookiesSnapshotIfMissing()
	}

	c.mu.Lock()
	if c.cookies == nil {
		c.cookies = make(map[string]string)
	}

	changed := false

	for _, cookie := range responseCookies {
		if cookie.Name == "" {
			continue
		}

		if cookie.Value == "" || cookie.MaxAge < 0 || (!cookie.Expires.IsZero() && cookie.Expires.Before(time.Now())) {
			if _, exists := c.cookies[cookie.Name]; exists {
				delete(c.cookies, cookie.Name)
				changed = true
			}
			continue
		}

		if currentValue, exists := c.cookies[cookie.Name]; exists && currentValue == cookie.Value {
			continue
		}

		c.cookies[cookie.Name] = cookie.Value
		changed = true
	}

	snapshot := normalizeCookies(c.cookies)
	cookiesPath := c.cookiesPath
	c.mu.Unlock()

	if !changed {
		return c.persistCookiesSnapshotIfMissing()
	}

	if cookiesPath == "" {
		cookiesPath = resolveCookiesFilePath("")
	}

	if err := persistCookiesToFile(cookiesPath, snapshot); err != nil {
		return fmt.Errorf("persist cookies: %w", err)
	}

	return nil
}

func (c *Client) persistCookiesSnapshotIfMissing() error {
	c.mu.RLock()
	snapshot := normalizeCookies(c.cookies)
	cookiesPath := c.cookiesPath
	c.mu.RUnlock()

	if len(snapshot) == 0 {
		return nil
	}

	if cookiesPath == "" {
		cookiesPath = resolveCookiesFilePath("")
	}

	exists, err := cookiesFileExists(cookiesPath)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	if err := persistCookiesToFile(cookiesPath, snapshot); err != nil {
		return fmt.Errorf("persist cookies: %w", err)
	}

	return nil
}

func (c *Client) detectExHentaiAuthFailure(resp *http.Response, body []byte, cookies map[string]string) (string, bool) {
	if !strings.EqualFold(c.host, "exhentai.org") || resp == nil {
		return "", false
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(contentType, "text/html") {
		return "", false
	}

	igneous, ok := cookies["igneous"]
	if !ok || !strings.EqualFold(igneous, "mystery") {
		return "", false
	}

	if strings.Contains(contentType, "text/html") && len(bytes.TrimSpace(body)) == 0 {
		return "received blank HTML with igneous=mystery", true
	}
	if strings.Contains(contentType, "text/html") && isEmptyHTMLShell(body) {
		return "received empty HTML shell with igneous=mystery", true
	}

	return "", false
}

func isEmptyHTMLShell(body []byte) bool {
	trimmed := strings.ToLower(strings.TrimSpace(string(body)))
	trimmed = strings.ReplaceAll(trimmed, "\n", "")
	trimmed = strings.ReplaceAll(trimmed, "\r", "")
	trimmed = strings.ReplaceAll(trimmed, "\t", "")
	trimmed = strings.ReplaceAll(trimmed, " ", "")

	return trimmed == "<html><head></head><body></body></html>" ||
		trimmed == "<html><head/><body/></html>"
}

func (c *Client) validateResponse(resp *http.Response, body []byte) error {
	return c.validateResponseWithCookies(resp, body, c.cookiesWithResponse(nil))
}

func (c *Client) validateResponseWithCookies(resp *http.Response, body []byte, cookies map[string]string) error {
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("auth failed with status code %d: %w", resp.StatusCode, ErrAuthRequired)
	}

	if marker, ok := isAuthFailureBody(body); ok {
		return fmt.Errorf("auth failed, detected marker %q: %w", marker, ErrAuthRequired)
	}

	if reason, ok := c.detectExHentaiAuthFailure(resp, body, cookies); ok {
		return fmt.Errorf("auth failed, detected ExHentai session issue (%s): %w", reason, ErrAuthRequired)
	}

	if isTransientStatusCode(resp.StatusCode) {
		return fmt.Errorf("%w", &TransientError{
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		})
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	return nil
}

// parseRetryAfter parses the HTTP Retry-After header, which may be either a
// number of seconds or an HTTP-date. It returns 0 when the header is absent,
// malformed, or points to a time in the past.
func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}

	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}

	if t, err := http.ParseTime(value); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}

	return 0
}

func (c *Client) apiURL() string {
	host := strings.ToLower(c.host)
	switch host {
	case "e-hentai.org", "exhentai.org":
		return "https://api.e-hentai.org/api.php"
	default:
		return fmt.Sprintf("https://%s/api.php", c.host)
	}
}

// Get performs a GET request
func (c *Client) Get(url string) ([]byte, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	// Set headers
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36")
	req.Header.Set("Referer", fmt.Sprintf("https://%s", c.host))
	req.Header.Set("DNT", "1")
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	req.Header.Set("sec-ch-ua", `"Chromium";v="130", "Google Chrome";v="130", "Not?A_Brand";v="99"`)
	req.Header.Set("sec-ch-ua-mobile", "?0")
	req.Header.Set("sec-ch-ua-platform", `"Windows"`)
	req.Header.Set("sec-fetch-dest", "document")
	req.Header.Set("sec-fetch-mode", "navigate")
	req.Header.Set("sec-fetch-site", "same-origin")
	req.Header.Set("sec-fetch-user", "?1")

	if cookieHeader := c.cookieHeader(); cookieHeader != "" {
		req.Header.Set("Cookie", cookieHeader)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	// If FlareSolverr is configured and the response looks like a Cloudflare challenge, retry through it.
	// Skip FlareSolverr for temporary IP bans since retrying from the same IP cannot bypass a ban.
	if c.flareSolverrEnabled && c.flareSolverrURL != "" {
		if _, isCF := suspectedAbnormalWebPageReason(body); isCF && !isTemporaryBanBody(body) {
			if err := c.updateCookies(resp); err != nil {
				return nil, err
			}
			return c.flareSolverrGet(url, c.flareSolverrURL)
		}
	}

	if err := c.validateResponseWithCookies(resp, body, c.cookiesWithResponse(resp)); err != nil {
		return nil, err
	}

	if err := c.updateCookies(resp); err != nil {
		return nil, err
	}

	return body, nil
}

// Post performs a POST request with JSON body
func (c *Client) Post(url string, jsonData []byte) ([]byte, error) {
	req, err := http.NewRequest("POST", url, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	// Set headers
	req.Header.Set("Accept", "application/json;q=0.9,*/*")
	req.Header.Set("Accept-Language", "en-US;q=0.9,en;q=0.8")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36")
	req.Header.Set("DNT", "1")
	req.ContentLength = int64(len(jsonData))

	if cookieHeader := c.cookieHeader(); cookieHeader != "" {
		req.Header.Set("Cookie", cookieHeader)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	if err := c.validateResponseWithCookies(resp, body, c.cookiesWithResponse(resp)); err != nil {
		return nil, err
	}

	if err := c.updateCookies(resp); err != nil {
		return nil, err
	}

	return body, nil
}
