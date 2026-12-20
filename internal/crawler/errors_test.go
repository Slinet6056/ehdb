package crawler

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestIsAuthFailureBody(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantHit bool
	}{
		{
			name:    "redirect marker",
			body:    "Please stand by while we redirect you...",
			wantHit: true,
		},
		{
			name:    "privileges marker",
			body:    "You do not have sufficient privileges to access this page.",
			wantHit: true,
		},
		{
			name:    "sad panda marker",
			body:    "Sad Panda",
			wantHit: true,
		},
		{
			name:    "normal gallery page",
			body:    "<html><title>E-Hentai Galleries</title></html>",
			wantHit: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ok := isAuthFailureBody([]byte(tt.body))
			if ok != tt.wantHit {
				t.Fatalf("unexpected marker result: got %v want %v", ok, tt.wantHit)
			}
		})
	}
}

func TestRetryAbortOnAuthFailure(t *testing.T) {
	attempts := 0

	_, err := Retry(RetryConfig{MaxRetries: 3}, func() (int, error) {
		attempts++
		return 0, fmt.Errorf("request denied: %w", ErrAuthRequired)
	})

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	if !errors.Is(err, ErrAuthRequired) {
		t.Fatalf("expected auth error, got %v", err)
	}

	if attempts != 1 {
		t.Fatalf("expected 1 attempt, got %d", attempts)
	}
}

func TestRetryVoidAbortOnAuthFailure(t *testing.T) {
	attempts := 0

	err := RetryVoid(RetryConfig{MaxRetries: 3}, func() error {
		attempts++
		return fmt.Errorf("request denied: %w", ErrAuthRequired)
	})

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	if !errors.Is(err, ErrAuthRequired) {
		t.Fatalf("expected auth error, got %v", err)
	}

	if attempts != 1 {
		t.Fatalf("expected 1 attempt, got %d", attempts)
	}
}

func TestAbnormalGalleryListPageReason(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		wantOk bool
	}{
		{
			name:   "temporary ban marker",
			body:   "Your IP address has been temporarily banned. (The ban expires in 4 minutes and 58 seconds)",
			wantOk: true,
		},
		{
			name:   "blank page",
			body:   "   \n\t  ",
			wantOk: true,
		},
		{
			name:   "challenge page",
			body:   "<html><title>Just a moment</title><body>Checking your browser before accessing</body></html>",
			wantOk: true,
		},
		{
			name:   "normal list page",
			body:   `<html><body><div class="searchnav"></div><script>var nexturl="https://e-hentai.org/?next=123";</script><span class="posted_foo">2026-03-30 12:00</span></body></html>`,
			wantOk: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ok := abnormalGalleryListPageReason([]byte(tt.body))
			if ok != tt.wantOk {
				t.Fatalf("unexpected abnormal result: got %v want %v", ok, tt.wantOk)
			}
		})
	}
}

// withFastBackoff shrinks the transient backoff durations for the duration of a
// test so retry loops don't sleep for real seconds.
func withFastBackoff(t *testing.T) {
	t.Helper()
	base, max := transientBaseBackoff, transientMaxBackoff
	transientBaseBackoff = time.Millisecond
	transientMaxBackoff = 5 * time.Millisecond
	t.Cleanup(func() {
		transientBaseBackoff = base
		transientMaxBackoff = max
	})
}

func TestRetryUsesTransientBudget(t *testing.T) {
	withFastBackoff(t)
	attempts := 0

	_, err := Retry(RetryConfig{MaxRetries: 2, TransientRetryTimes: 4}, func() (int, error) {
		attempts++
		return 0, fmt.Errorf("fetch page: %w", &TransientError{StatusCode: 503})
	})

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	// Should attempt exactly TransientRetryTimes times, not MaxRetries.
	if attempts != 4 {
		t.Fatalf("expected 4 attempts, got %d", attempts)
	}

	var te *TransientError
	if !errors.As(err, &te) {
		t.Fatalf("expected wrapped TransientError, got %v", err)
	}
}

func TestRetryTransientThenSuccess(t *testing.T) {
	withFastBackoff(t)
	attempts := 0

	got, err := Retry(RetryConfig{MaxRetries: 1, TransientRetryTimes: 3}, func() (int, error) {
		attempts++
		if attempts < 2 {
			return 0, fmt.Errorf("fetch page: %w", &TransientError{StatusCode: 502})
		}
		return 42, nil
	})

	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if got != 42 {
		t.Fatalf("expected 42, got %d", got)
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts, got %d", attempts)
	}
}

func TestRetryNormalErrorKeepsSmallBudget(t *testing.T) {
	attempts := 0

	err := RetryVoid(RetryConfig{MaxRetries: 1, TransientRetryTimes: 6}, func() error {
		attempts++
		return fmt.Errorf("parse failure")
	})

	if err == nil {
		t.Fatal("expected error, got nil")
	}

	// Ordinary errors must not borrow the larger transient budget: a bug that
	// routed them through it would yield 6 attempts instead of 1.
	if attempts != 1 {
		t.Fatalf("expected 1 attempt, got %d", attempts)
	}
}

func TestIsTransientStatusCode(t *testing.T) {
	transient := []int{429, 500, 502, 503, 504}
	for _, code := range transient {
		if !isTransientStatusCode(code) {
			t.Fatalf("expected %d to be transient", code)
		}
	}

	notTransient := []int{200, 301, 400, 401, 403, 404}
	for _, code := range notTransient {
		if isTransientStatusCode(code) {
			t.Fatalf("expected %d to not be transient", code)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	if d := parseRetryAfter("30"); d != 30*time.Second {
		t.Fatalf("expected 30s, got %v", d)
	}
	if d := parseRetryAfter(""); d != 0 {
		t.Fatalf("expected 0 for empty, got %v", d)
	}
	if d := parseRetryAfter("0"); d != 0 {
		t.Fatalf("expected 0 for zero seconds, got %v", d)
	}
	if d := parseRetryAfter("not-a-number"); d != 0 {
		t.Fatalf("expected 0 for garbage, got %v", d)
	}
}

func TestIsTemporaryBanError(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantHit bool
	}{
		{
			name:    "temporary ban message",
			err:     errors.New("torrent page abnormal: Your IP address has been temporarily banned. (The ban expires in 4 minutes and 58 seconds): abnormal page response"),
			wantHit: true,
		},
		{
			name:    "this ip excessive pageloads ban without parentheses",
			err:     errors.New("gallery list page abnormal: This IP address has been temporarily banned for excessive pageloads which indicates that you are using automated mirroring/harvesting software or share the IP address with someone who does. The ban expires in 4 minutes and 49 seconds: abnormal page response"),
			wantHit: true,
		},
		{
			name:    "ip address embedded before temporarily banned",
			err:     errors.New("gallery list page abnormal: Your IP address 1.2.3.4 has been temporarily banned for excessive pageloads. The ban expires in 4 minutes and 49 seconds: abnormal page response"),
			wantHit: true,
		},
		{
			name:    "cloudflare challenge only",
			err:     errors.New("torrent page abnormal: cloudflare: abnormal page response"),
			wantHit: false,
		},
		{
			name:    "nil error",
			err:     nil,
			wantHit: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isTemporaryBanError(tt.err)
			if got != tt.wantHit {
				t.Fatalf("unexpected temporary ban result: got %v want %v", got, tt.wantHit)
			}
		})
	}
}

func TestSuspectedAbnormalWebPageReason(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantOk     bool
		wantReason string
	}{
		{
			name:   "normal torrent page with just a moment in filename",
			body:   `<html><head><title>Torrent Download</title></head><body><div id="torrentinfo">http://ehtracker.org/4389953/announce<td>[Artist] Just a Moment [English].zip</td></div></body></html>`,
			wantOk: false,
		},
		{
			name:   "normal torrent page with just a momentary in HTML title",
			body:   `<html lang="en"><head><title>Torrents for [Tatsuno koko]It Was Just a Momentary Lapse in Judgment. [ Mahou Tsukai no Yoru ) - ExHentai.org</title></head><body><div>http://ehtracker.org/4389953/announce</div></body></html>`,
			wantOk: false,
		},
		{
			name:   "normal EH page title with just a moment even without torrent structure",
			body:   `<html lang="en"><head><title>Torrents for It Was Just a Momentary Lapse - ExHentai.org</title></head><body><p>Empty</p></body></html>`,
			wantOk: false,
		},
		{
			name:   "normal gallery page with generic markers in body",
			body:   `<html><head><title>E-Hentai Galleries</title></head><body><div class="searchnav"></div><div class="glink">Attention Required: Access Denied Captcha</div></body></html>`,
			wantOk: false,
		},
		{
			name:   "titleless EH torrent fragment with just a moment",
			body:   `<form>http://ehtracker.org/4389953/announce<a>Just a Moment.zip</a></form>`,
			wantOk: false,
		},
		{
			name:       "cloudflare just a moment title",
			body:       `<html><head><title>Just a moment...</title></head><body>Please wait</body></html>`,
			wantOk:     true,
			wantReason: "just a moment",
		},
		{
			name:       "cloudflare attention required title",
			body:       `<html><head><title>Attention Required! | Cloudflare</title></head><body>Blocked</body></html>`,
			wantOk:     true,
			wantReason: "attention required",
		},
		{
			name:       "cloudflare cf_chl_opt marker",
			body:       `<html><head><title>E-Hentai</title></head><body><script>window._cf_chl_opt={};</script></body></html>`,
			wantOk:     true,
			wantReason: "cf_chl_opt",
		},
		{
			name:       "plain text access denied",
			body:       `Access denied`,
			wantOk:     true,
			wantReason: "access denied",
		},
		{
			name:   "temporary IP ban",
			body:   `Your IP address has been temporarily banned. (The ban expires in 4 minutes and 58 seconds)`,
			wantOk: true,
		},
		{
			name:       "HTML wrapped excessive pageloads IP ban without parentheses",
			body:       `<html><head></head><body>This IP address has been temporarily banned for excessive pageloads which indicates that you are using automated mirroring/harvesting software or share the IP address with someone who does. The ban expires in 4 minutes and 49 seconds</body></html>`,
			wantOk:     true,
			wantReason: `This IP address has been temporarily banned for excessive pageloads which indicates that you are using automated mirroring/harvesting software or share the IP address with someone who does. The ban expires in 4 minutes and 49 seconds`,
		},
		{
			name:       "IP address included before temporarily banned",
			body:       `<html><head></head><body>Your IP address 1.2.3.4 has been temporarily banned for excessive pageloads which indicates that you are using automated mirroring/harvesting software or share the IP address with someone who does. The ban expires in 4 minutes and 49 seconds</body></html>`,
			wantOk:     true,
			wantReason: `Your IP address 1.2.3.4 has been temporarily banned for excessive pageloads which indicates that you are using automated mirroring/harvesting software or share the IP address with someone who does. The ban expires in 4 minutes and 49 seconds`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, ok := suspectedAbnormalWebPageReason([]byte(tt.body))
			if ok != tt.wantOk {
				t.Fatalf("unexpected abnormal result: got (%q, %v) want ok=%v", reason, ok, tt.wantOk)
			}
			if tt.wantReason != "" && reason != tt.wantReason {
				t.Fatalf("unexpected reason: got %q want %q", reason, tt.wantReason)
			}
		})
	}
}

func TestSanitizePageTextAndSnippet(t *testing.T) {
	raw := `<html><title>Just a moment...</title><body>
		http://ehtracker.org/4389953/0123456789abcdef0123456789abcdef/announce
		https://exhentai.org/torrent.php?gid=4389953&p=secretpasskey123&key=mykey
		Cookie: ipb_member_id=12345; ipb_pass_hash=deadbeef; igneous=secretigneous
	</body></html>`

	sanitized := sanitizePageText(raw)
	for _, secret := range []string{"0123456789abcdef0123456789abcdef", "secretpasskey123", "mykey", "12345", "deadbeef", "secretigneous"} {
		if strings.Contains(sanitized, secret) {
			t.Fatalf("expected secret %q to be redacted in %q", secret, sanitized)
		}
	}
	if !strings.Contains(sanitized, "http://ehtracker.org/4389953/[REDACTED]/announce") {
		t.Fatalf("expected tracker passkey to be redacted, got %q", sanitized)
	}

	snippet := abnormalPageSnippet([]byte(raw), "just a moment")
	if !strings.Contains(snippet, "Just a moment...") {
		t.Fatalf("expected snippet to contain matched context, got %q", snippet)
	}
	if strings.Contains(snippet, "0123456789abcdef0123456789abcdef") {
		t.Fatalf("expected snippet to redact passkey, got %q", snippet)
	}
}

func TestParseIPBanDuration(t *testing.T) {
	tests := []struct {
		name     string
		errMsg   string
		wantDur  time.Duration
		wantBool bool
	}{
		{
			name:     "parenthesized api ban message",
			errMsg:   "unmarshal response: invalid character (response body: Your IP address has been temporarily banned. (The ban expires in 4 minutes and 58 seconds))",
			wantDur:  4*time.Minute + 58*time.Second,
			wantBool: true,
		},
		{
			name:     "unparenthesized gallery list ban message",
			errMsg:   "gallery list page abnormal: This IP address has been temporarily banned for excessive pageloads which indicates that you are using automated mirroring/harvesting software or share the IP address with someone who does. The ban expires in 4 minutes and 49 seconds: abnormal page response",
			wantDur:  4*time.Minute + 49*time.Second,
			wantBool: true,
		},
		{
			name:     "html wrapped ban message without parentheses",
			errMsg:   "<html><head></head><body>Your IP address 1.2.3.4 has been temporarily banned for excessive pageloads. The ban expires in 1 hour, 2 minutes and 3 seconds</body></html>",
			wantDur:  1*time.Hour + 2*time.Minute + 3*time.Second,
			wantBool: true,
		},
		{
			name:     "days hours minutes seconds",
			errMsg:   "IP has been TEMPORARILY BANNED. The ban expires in 1 day, 2 hours, 3 minutes and 4 seconds.",
			wantDur:  26*time.Hour + 3*time.Minute + 4*time.Second,
			wantBool: true,
		},
		{
			name:     "seconds only",
			errMsg:   "gallery list page abnormal: This IP address has been temporarily banned. The ban expires in 45 seconds: abnormal page response",
			wantDur:  45 * time.Second,
			wantBool: true,
		},
		{
			name:     "api probe enriched ban message",
			errMsg:   "gallery list page abnormal: checking your browser before accessing (api probe: This IP address has been temporarily banned. The ban expires in 4 minutes and 22 seconds): abnormal page response",
			wantDur:  4*time.Minute + 22*time.Second,
			wantBool: true,
		},
		{
			name:     "missing temporarily banned phrase",
			errMsg:   "gallery list page abnormal: ban expires in 4 minutes and 49 seconds: abnormal page response",
			wantDur:  0,
			wantBool: false,
		},
		{
			name:     "missing duration numbers",
			errMsg:   "Your IP address has been temporarily banned. The ban expires in soon",
			wantDur:  0,
			wantBool: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotDur, gotBool := parseIPBanDuration(tt.errMsg)
			if gotBool != tt.wantBool || gotDur != tt.wantDur {
				t.Fatalf("parseIPBanDuration(%q) = (%v, %v), want (%v, %v)", tt.errMsg, gotDur, gotBool, tt.wantDur, tt.wantBool)
			}
		})
	}
}
