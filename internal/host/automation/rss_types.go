package automation

import (
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	DefaultRSSDefaultInterval      = 15 * time.Minute
	MinRSSDefaultInterval          = 1 * time.Minute
	DefaultRSSMinInterval          = 1 * time.Minute
	MinRSSMinInterval              = 30 * time.Second
	DefaultRSSFetchTimeout         = 30 * time.Second
	MinRSSFetchTimeout             = 1 * time.Second
	DefaultRSSMaxFeedBytes         = int64(4 << 20)
	MaxRSSMaxFeedBytesLimit        = int64(16 << 20)
	DefaultRSSMaxConcurrentFetches = 3
	MaxRSSMaxConcurrentFetches     = 16
	DefaultRSSMaxItemsPerFeed      = 200
	MaxRSSMaxItemsPerFeed          = 2000
	DefaultRSSSeenRetentionDays    = 90
	MaxRSSSeenRetentionDays        = 3650

	MaxRSSBackoff          = 6 * time.Hour
	RSSPruneInterval       = 6 * time.Hour
	MaxRSSRuleRegexBytes   = 1024
	MaxRSSFeedHeaders      = 64
	MaxRSSRuleMatchFields  = 16
	MaxRSSTestSampleItems  = 2000
	DefaultRSSRulePriority = 100
)

// DefaultRSSMatchFields returns the default match field set for a new RSS rule.
func DefaultRSSMatchFields() []RSSMatchField {
	return []RSSMatchField{RSSMatchFieldTitle}
}

// ParseRSSMatchFieldInput parses a match field name, accepting "categories" as an alias for "category".
func ParseRSSMatchFieldInput(raw string) (RSSMatchField, error) {
	if strings.EqualFold(strings.TrimSpace(raw), "categories") {
		return RSSMatchFieldCategory, nil
	}
	return ParseRSSMatchField(raw)
}

type RSSControllerConfig struct {
	Enabled              bool
	DefaultInterval      algebraic.Duration
	MinInterval          algebraic.Duration
	FetchTimeout         algebraic.Duration
	MaxFeedBytes         option.ByteSize
	MaxConcurrentFetches int
	MaxItemsPerFeed      int
	SeenRetentionDays    int
	Clock                ports.Clock
	Entropy              ports.Entropy
	HTTP                 HTTPClientProvider
	Enqueuer             TaskEnqueuer
	Store                RSSStore
	Logger               *slog.Logger
}

// RSSFeedRecord is the persistence representation exchanged across RSSStore.
type RSSFeedRecord struct {
	ID                  string
	Name                string
	URL                 string
	Enabled             bool
	PollInterval        algebraic.Duration
	Cookie              string
	Headers             map[string]string
	UserAgent           string
	Backfill            bool
	DefaultCategory     string
	DefaultTags         []string
	ETag                string
	LastModified        string
	Seeded              bool
	ConsecutiveFailures int
	LastAttemptAt       time.Time
	LastSuccessAt       time.Time
	NextPollAt          time.Time
	LastError           string
	LastItemCount       int
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// RSSFeedPollState captures background poll state persisted independently of feed configuration edits.
type RSSFeedPollState struct {
	ID                  string
	ETag                string
	LastModified        string
	Seeded              bool
	ConsecutiveFailures int
	LastAttemptAt       time.Time
	LastSuccessAt       time.Time
	NextPollAt          time.Time
	LastError           string
	LastItemCount       int
	UpdatedAt           time.Time
}

// RSSFeed is the redacted read view of an RSS subscription returned by RSSController.
type RSSFeed struct {
	ID                  string
	Name                string
	URL                 string
	Enabled             bool
	PollInterval        algebraic.Duration
	HasCookie           bool
	Headers             map[string]string
	UserAgent           string
	Backfill            bool
	DefaultCategory     string
	DefaultTags         []string
	ETag                string
	LastModified        string
	Seeded              bool
	ConsecutiveFailures int
	LastAttemptAt       time.Time
	LastSuccessAt       time.Time
	NextPollAt          time.Time
	LastError           string
	LastItemCount       int
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type CreateRSSFeedInput struct {
	Name            string
	URL             string
	Enabled         *bool
	PollInterval    algebraic.Duration
	Cookie          string
	Headers         map[string]string
	UserAgent       string
	Backfill        bool
	DefaultCategory string
	DefaultTags     []string
}

type PatchRSSFeedInput struct {
	Name            *string
	URL             *string
	Enabled         *bool
	PollInterval    *algebraic.Duration
	Cookie          *string
	ClearCookie     bool
	Headers         *map[string]string
	ClearHeaders    bool
	UserAgent       *string
	Backfill        *bool
	DefaultCategory *string
	DefaultTags     *[]string
}

type RSSRule struct {
	ID                  string
	Name                string
	Enabled             bool
	Priority            int
	FeedIDs             []string
	IncludeRegex        string
	ExcludeRegex        string
	CaseSensitive       bool
	MatchFields         []RSSMatchField
	MinSizeBytes        int64
	MaxSizeBytes        int64
	EpisodeFilter       string
	SmartEpisode        bool
	Category            string
	AutoCreateCategory  bool
	Tags                []string
	SaveDir             string
	Paused              bool
	StopOnMatch         bool
	MaxDownloadsPerPoll int
	MatchedCount        int64
	LastMatchedAt       time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type CreateRSSRuleInput struct {
	Name                string
	Enabled             *bool
	Priority            *int
	FeedIDs             []string
	IncludeRegex        string
	ExcludeRegex        string
	CaseSensitive       bool
	MatchFields         []RSSMatchField
	MinSizeBytes        int64
	MaxSizeBytes        int64
	EpisodeFilter       string
	SmartEpisode        bool
	Category            string
	AutoCreateCategory  bool
	Tags                []string
	SaveDir             string
	Paused              bool
	StopOnMatch         *bool
	MaxDownloadsPerPoll int
}

type PatchRSSRuleInput struct {
	Name                *string
	Enabled             *bool
	Priority            *int
	FeedIDs             *[]string
	IncludeRegex        *string
	ExcludeRegex        *string
	CaseSensitive       *bool
	MatchFields         *[]RSSMatchField
	MinSizeBytes        *int64
	MaxSizeBytes        *int64
	EpisodeFilter       *string
	SmartEpisode        *bool
	Category            *string
	AutoCreateCategory  *bool
	Tags                *[]string
	SaveDir             *string
	Paused              *bool
	StopOnMatch         *bool
	MaxDownloadsPerPoll *int
}

// RSSFeedItem represents a normalized entry extracted from RSS 2.0, Atom 1.0, RSS 1.0/RDF, or Torznab feeds.
type RSSFeedItem struct {
	GUID          string
	ItemKey       string
	Title         string
	Description   string
	Link          string
	Categories    []string
	PublishedAt   time.Time
	SizeBytes     int64
	DownloadURL   string
	DownloadMIME  string
	IsTorrentHint bool
	InfoHash      task.InfoHash
	LinkHash      string
}

type RSSRefreshSummary struct {
	FeedID          string
	FeedName        string
	NotModified     bool
	Seeded          bool
	ItemsFetched    int
	ItemsSeeded     int
	ItemsEnqueued   int
	ItemsDuplicate  int
	ItemsEpisodeDup int
	ItemsFiltered   int
	ItemsError      int
	TaskIDs         []task.TaskID
	Error           string
	RefreshedAt     time.Time
}

type RSSRefreshAllSummary struct {
	FeedsTotal       int
	FeedsOK          int
	FeedsNotModified int
	FeedsError       int
	ItemsEnqueued    int
	Results          []RSSRefreshSummary
	RefreshedAt      time.Time
}

type TestRSSRuleSampleItem struct {
	GUID        string
	Title       string
	Description string
	Link        string
	DownloadURL string
	Categories  []string
	SizeBytes   int64
	InfoHash    string
	PublishedAt time.Time
}

type TestRSSRuleInput struct {
	RuleID      string
	Rule        *CreateRSSRuleInput
	FeedID      string
	SampleItems []TestRSSRuleSampleItem
}

type TestRSSRuleItemResult struct {
	Title               string
	DownloadURLRedacted string
	SizeBytes           int64
	Matched             bool
	MatchedRuleID       string
	Reason              string
	EpisodeKeys         []string
	DedupStatus         string
	Category            string
	Tags                []string
}

type TestRSSRuleResult struct {
	FeedID       string
	RuleID       string
	TotalItems   int
	MatchedItems int
	Items        []TestRSSRuleItemResult
}

type RSSSeenItemRecord struct {
	ID                  int64
	FeedID              string
	ItemKey             string
	GUID                string
	LinkHash            string
	InfoHash            string
	EpisodeKey          string
	Title               string
	DownloadURLRedacted string
	SizeBytes           int64
	PublishedAt         time.Time
	Status              RSSItemStatus
	RuleID              string
	TaskID              task.TaskID
	ErrorMessage        string
	SeenAt              time.Time
}

type RSSSeenItemFilter struct {
	FeedID string
	RuleID string
	Status RSSItemStatus
	Query  string
	Limit  int
	Offset int
}

type RSSSeenItemPage struct {
	Items []RSSSeenItemRecord
	Total int64
}

type RSSRuleEpisodeRecord struct {
	RuleID     string
	EpisodeKey string
	Title      string
	TaskID     task.TaskID
	InfoHash   string
	CreatedAt  time.Time
}

type RSSMetricsSnapshot struct {
	FeedsActive           int
	RulesActive           int
	PollsOKTotal          uint64
	PollsNotModifiedTotal uint64
	PollsErrorTotal       uint64
	ItemsSeededTotal      uint64
	ItemsEnqueuedTotal    uint64
	ItemsDuplicateTotal   uint64
	ItemsEpisodeDupTotal  uint64
	ItemsFilteredTotal    uint64
	ItemsErrorTotal       uint64
}

// rssFeedAuth holds feed credentials strictly in memory using secret.Box.
// It is never JSON-tagged, persisted directly, formatted, or logged.
type rssFeedAuth struct {
	cookie           secret.Box
	sensitiveHeaders map[string]secret.Box
	plainHeaders     map[string]string
}

func newRSSFeedAuth(cookie string, headers map[string]string) rssFeedAuth {
	auth := rssFeedAuth{
		sensitiveHeaders: make(map[string]secret.Box),
		plainHeaders:     make(map[string]string),
	}
	if trimmed := strings.TrimSpace(cookie); trimmed != "" {
		auth.cookie = secret.New(trimmed)
	}
	for k, v := range headers {
		if redact.IsSensitiveHeader(k) {
			auth.sensitiveHeaders[k] = secret.New(v)
		} else {
			auth.plainHeaders[k] = v
		}
	}
	return auth
}

func (a rssFeedAuth) hasCookie() bool {
	return a.cookie.IsValid() && a.cookie.Len() > 0
}

func (a rssFeedAuth) cookieValue() string {
	val, ok := a.cookie.Reveal()
	if !ok {
		return ""
	}
	return val
}

func (a rssFeedAuth) applyToRequest(req *http.Request) {
	if req == nil {
		return
	}
	for k, v := range a.plainHeaders {
		req.Header.Set(k, v)
	}
	for k, box := range a.sensitiveHeaders {
		if val, ok := box.Reveal(); ok {
			req.Header.Set(k, val)
		}
	}
	if cookieVal, ok := a.cookie.Reveal(); ok && cookieVal != "" {
		req.Header.Set("Cookie", cookieVal)
	}
}

func (a rssFeedAuth) redactedHeaders() map[string]string {
	out := make(map[string]string, len(a.plainHeaders)+len(a.sensitiveHeaders))
	for k, v := range a.plainHeaders {
		out[k] = redact.HeaderValue(k, v)
	}
	for k := range a.sensitiveHeaders {
		out[k] = redact.Placeholder
	}
	return out
}

func (a rssFeedAuth) toStoreStrings() (string, map[string]string) {
	cookie := a.cookieValue()
	headers := make(map[string]string, len(a.plainHeaders)+len(a.sensitiveHeaders))
	maps.Copy(headers, a.plainHeaders)
	for k, box := range a.sensitiveHeaders {
		if val, ok := box.Reveal(); ok {
			headers[k] = val
		}
	}
	return cookie, headers
}

func (a rssFeedAuth) applyPatch(cookie *string, clearCookie bool, headers *map[string]string, clearHeaders bool) rssFeedAuth {
	nextSensitive := make(map[string]secret.Box, len(a.sensitiveHeaders))
	for k, box := range a.sensitiveHeaders {
		nextSensitive[k] = box
	}
	nextPlain := make(map[string]string, len(a.plainHeaders))
	maps.Copy(nextPlain, a.plainHeaders)
	next := rssFeedAuth{
		cookie:           a.cookie,
		sensitiveHeaders: nextSensitive,
		plainHeaders:     nextPlain,
	}
	if clearCookie {
		next.cookie = secret.None()
	} else if cookie != nil {
		next.cookie = secret.New(strings.TrimSpace(*cookie))
	}
	if clearHeaders {
		next.sensitiveHeaders = make(map[string]secret.Box)
		next.plainHeaders = make(map[string]string)
	} else if headers != nil {
		next.sensitiveHeaders, next.plainHeaders = replaceRSSHeadersPreservingRedacted(*headers, a.sensitiveHeaders)
	}
	return next
}

func replaceRSSHeadersPreservingRedacted(
	incoming map[string]string,
	prevSensitive map[string]secret.Box,
) (map[string]secret.Box, map[string]string) {
	nextSensitive := make(map[string]secret.Box)
	nextPlain := make(map[string]string)
	for k, v := range incoming {
		if !redact.IsSensitiveHeader(k) {
			nextPlain[k] = v
			continue
		}
		if v == redact.Placeholder {
			if prev, ok := lookupSensitiveHeaderCaseInsensitive(prevSensitive, k); ok {
				nextSensitive[k] = prev
				continue
			}
		}
		nextSensitive[k] = secret.New(v)
	}
	return nextSensitive, nextPlain
}

func lookupSensitiveHeaderCaseInsensitive(m map[string]secret.Box, key string) (secret.Box, bool) {
	if box, ok := m[key]; ok {
		return box, true
	}
	for k, box := range m {
		if strings.EqualFold(k, key) {
			return box, true
		}
	}
	return secret.None(), false
}

func validateRSSFeedHeaderMap(headers map[string]string) error {
	if len(headers) > MaxRSSFeedHeaders {
		return fmt.Errorf("%w: headers exceeds maximum of %d entries", ErrInvalidArgument, MaxRSSFeedHeaders)
	}
	for k, v := range headers {
		if !isValidRSSHeaderName(k) {
			return fmt.Errorf("%w: invalid header name", ErrInvalidArgument)
		}
		if hasASCIIControlChar(v) {
			return fmt.Errorf("%w: header value contains control characters", ErrInvalidArgument)
		}
	}
	return nil
}

func isValidRSSHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		b := name[i]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
			continue
		}
		switch b {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}
