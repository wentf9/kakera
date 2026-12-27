package automation

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	rssFeedAcceptHeader   = "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.8"
	maxRSSDrainErrorBytes = 4096
	maxRSSRedirects       = 5
)

type rssHTTPFetchResult struct {
	notModified  bool
	etag         string
	lastModified string
	items        []RSSFeedItem
}

func (c *RSSController) fetchFeedHTTP(
	ctx context.Context,
	feed RSSFeedRecord,
	auth rssFeedAuth,
	conditional bool,
) (rssHTTPFetchResult, error) {
	baseClient := c.http.SubscriptionHTTPClient(c.fetchTimeout)
	if baseClient == nil {
		return rssHTTPFetchResult{}, ErrControllerClosed
	}
	client := wrapRSSRedirectClient(baseClient)

	reqCtx, cancel := context.WithTimeout(ctx, c.fetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, feed.URL, nil)
	if err != nil {
		return rssHTTPFetchResult{}, fmt.Errorf("%w: build GET request for %s", ErrInvalidArgument, redact.URL(feed.URL))
	}
	auth.applyToRequest(req)
	if feed.UserAgent != "" {
		req.Header.Set("User-Agent", feed.UserAgent)
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", rssFeedAcceptHeader)
	}
	if conditional {
		if feed.ETag != "" {
			req.Header.Set("If-None-Match", feed.ETag)
		}
		if feed.LastModified != "" {
			req.Header.Set("If-Modified-Since", feed.LastModified)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		if isContextAbort(ctx.Err(), err) {
			return rssHTTPFetchResult{}, ctx.Err()
		}
		return rssHTTPFetchResult{}, fmt.Errorf("fetch feed %s: %s", redact.URL(feed.URL), redact.Error(err))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRSSDrainErrorBytes))
		_ = resp.Body.Close()
	}()

	etag := strings.TrimSpace(stripASCIIControlChars(resp.Header.Get("ETag")))
	lastMod := strings.TrimSpace(stripASCIIControlChars(resp.Header.Get("Last-Modified")))
	if resp.StatusCode == http.StatusNotModified {
		if etag == "" {
			etag = feed.ETag
		}
		if lastMod == "" {
			lastMod = feed.LastModified
		}
		return rssHTTPFetchResult{notModified: true, etag: etag, lastModified: lastMod}, nil
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return rssHTTPFetchResult{}, fmt.Errorf("fetch feed %s: HTTP %d", redact.URL(feed.URL), resp.StatusCode)
	}
	if resp.ContentLength > c.maxFeedBytes {
		return rssHTTPFetchResult{}, fmt.Errorf("%w: feed %s exceeds %d-byte limit", ErrFileTooLarge, redact.URL(feed.URL), c.maxFeedBytes)
	}
	items, parseErr := ParseRSSFeed(resp.Body, c.maxFeedBytes, c.maxItemsPerFeed)
	if parseErr != nil {
		return rssHTTPFetchResult{}, parseErr
	}
	return rssHTTPFetchResult{etag: etag, lastModified: lastMod, items: items}, nil
}

func wrapRSSRedirectClient(base *http.Client) *http.Client {
	cloned := *base
	origCheck := base.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		} else {
			if len(via) > maxRSSRedirects {
				return fmt.Errorf("too many redirects (limit %d)", maxRSSRedirects)
			}
			if req == nil || req.URL == nil || (!strings.EqualFold(req.URL.Scheme, "http") && !strings.EqualFold(req.URL.Scheme, "https")) {
				return fmt.Errorf("unsupported redirect URL")
			}
		}
		if rssRedirectChangesOriginOrDowngrades(req.URL, via) {
			stripSensitiveRedirectHeaders(req.Header)
		}
		return nil
	}
	return &cloned
}

func rssRedirectChangesOriginOrDowngrades(next *url.URL, via []*http.Request) bool {
	if len(via) == 0 || next == nil {
		return false
	}
	prev := via[0].URL
	for i := 1; i < len(via); i++ {
		if rssHopChangesOriginOrDowngrades(prev, via[i].URL) {
			return true
		}
		prev = via[i].URL
	}
	return rssHopChangesOriginOrDowngrades(prev, next) || rssHopChangesOriginOrDowngrades(via[0].URL, next)
}

func rssHopChangesOriginOrDowngrades(from, to *url.URL) bool {
	if from == nil || to == nil {
		return true
	}
	if strings.EqualFold(from.Scheme, "https") && strings.EqualFold(to.Scheme, "http") {
		return true
	}
	fh, fp := rssCanonicalHostPort(from)
	th, tp := rssCanonicalHostPort(to)
	return fh != th || fp != tp
}

func rssCanonicalHostPort(u *url.URL) (host, port string) {
	host = strings.ToLower(u.Hostname())
	port = u.Port()
	if port == "" {
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		} else if strings.EqualFold(u.Scheme, "http") {
			port = "80"
		}
	}
	return host, port
}

func stripSensitiveRedirectHeaders(h http.Header) {
	for k := range h {
		if redact.IsSensitiveHeader(k) {
			h.Del(k)
		}
	}
}

func torrentCookieForSameOrigin(feedURL, downloadURL string, auth rssFeedAuth) string {
	if !auth.hasCookie() {
		return ""
	}
	fu, err := url.Parse(feedURL)
	if err != nil {
		return ""
	}
	du, err := url.Parse(downloadURL)
	if err != nil {
		return ""
	}
	if !strings.EqualFold(fu.Scheme, du.Scheme) || rssHopChangesOriginOrDowngrades(fu, du) {
		return ""
	}
	return auth.cookieValue()
}
