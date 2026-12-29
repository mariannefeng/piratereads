package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

// Goodreads sits behind AWS WAF, which answers requests without a valid
// aws-waf-token cookie with an empty 202 and `x-amzn-waf-action: challenge`.
// The token comes from solving a JavaScript challenge and only lasts ~5 minutes,
// so we keep one headless Chrome tab around to solve it, refresh it on a timer,
// and hand its cookies to the plain net/http client that does the real fetching.

const (
	wafRefreshInterval = 3 * time.Minute // token lives ~5 minutes
	wafRefreshTimeout  = 45 * time.Second
	wafTokenCookie     = "aws-waf-token"
	// Must be a page WAF actually challenges: the homepage and book pages
	// aren't, /review/list and /user/show are.
	wafRefreshURL = goodreadsBaseURL + "/review/list"
)

var errNoToken = errors.New("challenge did not produce an aws-waf-token")

type goodreadsSession struct {
	seedCookie string // GOODREADS_COOKIE: long-lived login cookies

	mu        sync.RWMutex
	cookie    string
	userAgent string

	refreshMu sync.Mutex

	browserCtx    context.Context
	browserCancel context.CancelFunc
}

var session *goodreadsSession

func newGoodreadsSession(seedCookie string) *goodreadsSession {
	return &goodreadsSession{seedCookie: seedCookie, cookie: seedCookie}
}

func (s *goodreadsSession) headers() (cookie, userAgent string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cookie, s.userAgent
}

// run refreshes the token immediately and then on a timer until ctx is done.
func (s *goodreadsSession) run(ctx context.Context) {
	s.refresh()
	t := time.NewTicker(wafRefreshInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.refreshMu.Lock()
			s.closeBrowser()
			s.refreshMu.Unlock()
			return
		case <-t.C:
			s.refresh()
		}
	}
}

// refreshIfStale refreshes unless the cookies have already changed since a
// request was sent with usedCookie, so many concurrent requests hitting the
// same challenge trigger only one solve.
func (s *goodreadsSession) refreshIfStale(usedCookie string) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	if current, _ := s.headers(); current != usedCookie {
		return
	}
	s.refreshLocked()
}

// refresh solves a fresh challenge in the browser and stores the resulting cookies.
func (s *goodreadsSession) refresh() {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.refreshLocked()
}

func (s *goodreadsSession) refreshLocked() {
	start := time.Now()
	cookie, ua, err := s.solve()
	if err != nil {
		log.Printf("goodreads waf: refresh failed, keeping previous cookies: %v", err)
		s.closeBrowser() // relaunch from scratch next time
		return
	}

	s.mu.Lock()
	s.cookie, s.userAgent = cookie, ua
	s.mu.Unlock()
	log.Printf("goodreads waf: token refreshed in %s", time.Since(start).Round(100*time.Millisecond))
}

func (s *goodreadsSession) solve() (cookie, userAgent string, err error) {
	if err := s.ensureBrowser(); err != nil {
		return "", "", fmt.Errorf("starting browser: %w", err)
	}
	ctx, cancel := context.WithTimeout(s.browserCtx, wafRefreshTimeout)
	defer cancel()

	// Drop the current token so the page is forced to solve a new challenge.
	// DeleteCookies only matches on the exact domain and path the cookie was
	// set with, so look those up rather than guessing.
	cookies, err := browserCookies(ctx)
	if err != nil {
		return "", "", fmt.Errorf("reading cookies: %w", err)
	}
	oldToken := cookieValue(cookies, wafTokenCookie)
	for _, c := range cookies {
		if c.Name != wafTokenCookie {
			continue
		}
		del := network.DeleteCookies(c.Name).WithDomain(c.Domain).WithPath(c.Path)
		if err := chromedp.Run(ctx, del); err != nil {
			return "", "", fmt.Errorf("deleting old token: %w", err)
		}
	}

	if err := chromedp.Run(ctx, chromedp.Navigate(wafRefreshURL)); err != nil {
		return "", "", fmt.Errorf("loading %s: %w", wafRefreshURL, err)
	}

	for {
		cookies, err := browserCookies(ctx)
		if err != nil {
			return "", "", fmt.Errorf("reading cookies: %w", err)
		}
		// Require a token that differs from the old one, so a stale token that
		// survived deletion can never be mistaken for a fresh solve.
		if token := cookieValue(cookies, wafTokenCookie); token != "" && token != oldToken {
			// Park the tab on a blank page so Goodreads' JS isn't burning CPU
			// between refreshes.
			_ = chromedp.Run(ctx, chromedp.Navigate("about:blank"))
			_, ua := s.headers()
			return cookieHeader(cookies), ua, nil
		}
		select {
		case <-ctx.Done():
			return "", "", errNoToken
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (s *goodreadsSession) ensureBrowser() error {
	if s.browserCtx != nil && s.browserCtx.Err() == nil {
		return nil
	}

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("disable-dev-shm-usage", true),
	)
	if p := os.Getenv("CHROME_PATH"); p != "" {
		opts = append(opts, chromedp.ExecPath(p))
	}
	if os.Geteuid() == 0 {
		opts = append(opts, chromedp.NoSandbox) // Chrome refuses to sandbox as root (e.g. in Docker)
	}

	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), opts...)
	browserCtx, browserCancel := chromedp.NewContext(allocCtx)
	s.browserCtx = browserCtx
	s.browserCancel = func() { browserCancel(); allocCancel() }

	// Headless Chrome advertises itself as "HeadlessChrome", which Goodreads
	// blocks outright, so present the browser's real UA minus that marker. The
	// net/http client sends the same UA so both look like one client.
	var ua string
	if err := chromedp.Run(browserCtx, chromedp.Evaluate(`navigator.userAgent`, &ua)); err != nil {
		s.closeBrowser()
		return err
	}
	ua = strings.Replace(ua, "HeadlessChrome", "Chrome", 1)

	var seed []*network.CookieParam
	for _, kv := range strings.Split(s.seedCookie, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if !ok || name == wafTokenCookie {
			continue
		}
		seed = append(seed, &network.CookieParam{
			Name: name, Value: value, Domain: ".goodreads.com", Path: "/", Secure: true,
		})
	}

	err := chromedp.Run(browserCtx,
		emulation.SetUserAgentOverride(ua),
		network.SetCookies(seed),
	)
	if err != nil {
		s.closeBrowser()
		return err
	}

	s.mu.Lock()
	s.userAgent = ua
	s.mu.Unlock()
	log.Printf("goodreads waf: browser started (%s)", ua)
	return nil
}

func (s *goodreadsSession) closeBrowser() {
	if s.browserCancel != nil {
		s.browserCancel()
	}
	s.browserCtx, s.browserCancel = nil, nil
}

func browserCookies(ctx context.Context) ([]*network.Cookie, error) {
	var cookies []*network.Cookie
	err := chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		var err error
		cookies, err = network.GetCookies().WithUrls([]string{goodreadsBaseURL}).Do(ctx)
		return err
	}))
	return cookies, err
}

func cookieValue(cookies []*network.Cookie, name string) string {
	for _, c := range cookies {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func cookieHeader(cookies []*network.Cookie) string {
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

func isWAFChallenge(resp *http.Response) bool {
	return resp.Header.Get("x-amzn-waf-action") != ""
}

// goodreadsGet fetches a Goodreads URL with the session's current cookies. If
// WAF challenges the request, it refreshes the token once and retries.
func goodreadsGet(ctx context.Context, rawURL string) (*http.Response, error) {
	cookie, ua := session.headers()
	resp, err := doGoodreadsGet(ctx, rawURL, cookie, ua)
	if err != nil || !isWAFChallenge(resp) {
		return resp, err
	}
	resp.Body.Close()
	log.Printf("goodreads waf: challenged on %s, refreshing token and retrying", rawURL)
	session.refreshIfStale(cookie)
	cookie, ua = session.headers()
	return doGoodreadsGet(ctx, rawURL, cookie, ua)
}

// doGoodreadsGet sends one request, retrying once if goodreadsClient times out.
// Goodreads is sometimes very slow on a page it hasn't served recently, and the
// abandoned first attempt usually leaves it fast for the second.
func doGoodreadsGet(ctx context.Context, rawURL, cookie, ua string) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Cookie", cookie)
		if ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		resp, err := goodreadsClient.Do(req)

		// Only retry the client's own timeout. If the caller's ctx is done (its
		// deadline passed or the API client went away), give up.
		var netErr net.Error
		if attempt == 1 && errors.As(err, &netErr) && netErr.Timeout() && ctx.Err() == nil {
			log.Printf("goodreads: timed out after %s on %s, retrying once", goodreadsClient.Timeout, rawURL)
			continue
		}
		return resp, err
	}
}
