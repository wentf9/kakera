package automation

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
)

type WatchClock = ports.Clock

type WatchLogger = *slog.Logger

type WatchFS interface {
	LocalPathFlavor() pathalg.LocalPathFlavor
	EnsureRoot(dir pathalg.LocalDir, perm fs.FileMode) error
	OpenReadOnlyFS(dir pathalg.LocalDir) (fs.FS, io.Closer, error)
	//kakera:syncclosure
	//kakera:borrowed
	WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) error
}

type EnqueueURIRequest struct {
	URIs     []string
	Category algebraic.Option[task.CategoryName]
	Tags     []task.TagName
	SaveDir  string
	Paused   bool
	Name     string
	InfoHash algebraic.Option[task.InfoHash]
}

type EnqueueTorrentRequest struct {
	MetaBlob []byte
	Category algebraic.Option[task.CategoryName]
	Tags     []task.TagName
	SaveDir  string
	Paused   bool
}

type TaskEnqueuer interface {
	AddURI(ctx context.Context, req EnqueueURIRequest) (task.TaskID, error)
	AddTorrent(ctx context.Context, req EnqueueTorrentRequest) (task.TaskID, error)
	EnsureCategory(ctx context.Context, name task.CategoryName) error
}

type WatchStore interface {
	HasWatchProcessed(ctx context.Context, watchID, relPath, contentSHA256 string) (bool, error)
	InsertWatchHistory(ctx context.Context, record WatchHistoryRecord) error
	ListWatchHistory(ctx context.Context, filter WatchHistoryFilter) (WatchHistoryPage, error)
}

type HTTPClientProvider interface {
	SubscriptionHTTPClient(timeout time.Duration) *http.Client
	FetchTorrentMeta(ctx context.Context, rawURL string, cookie string, maxBytes int64, timeout time.Duration) ([]byte, error)
}

type RSSStore interface {
	ListRSSFeeds(ctx context.Context) ([]RSSFeedRecord, error)
	GetRSSFeed(ctx context.Context, id string) (RSSFeedRecord, error)
	CreateRSSFeed(ctx context.Context, rec RSSFeedRecord) error
	UpdateRSSFeed(ctx context.Context, rec RSSFeedRecord) error
	DeleteRSSFeed(ctx context.Context, id string) error
	UpdateRSSFeedPollState(ctx context.Context, state RSSFeedPollState) error

	ListRSSRules(ctx context.Context) ([]RSSRule, error)
	GetRSSRule(ctx context.Context, id string) (RSSRule, error)
	CreateRSSRule(ctx context.Context, rule RSSRule) error
	UpdateRSSRule(ctx context.Context, rule RSSRule) error
	DeleteRSSRule(ctx context.Context, id string) error
	IncrementRSSRuleMatched(ctx context.Context, id string, delta int64, matchedAt time.Time) error

	HasRSSSeenByItemKey(ctx context.Context, feedID, itemKey string) (bool, error)
	HasRSSSeenByLinkOrInfoHash(ctx context.Context, linkHash, infoHash string) (bool, error)
	InsertRSSSeenItems(ctx context.Context, items []RSSSeenItemRecord) (int64, error)
	ListRSSSeenItems(ctx context.Context, filter RSSSeenItemFilter) (RSSSeenItemPage, error)

	HasRSSRuleEpisode(ctx context.Context, ruleID, episodeKey string) (bool, error)
	RecordRSSRuleEpisodes(ctx context.Context, records []RSSRuleEpisodeRecord) (int64, error)
	ResetRSSRuleEpisodes(ctx context.Context, ruleID string) (int64, error)

	PruneAutomationHistory(ctx context.Context, cutoff time.Time) (rssDeleted, watchDeleted int64, err error)
}

type RelocateFS interface {
	LocalPathFlavor() pathalg.LocalPathFlavor
	OpenReadOnlyFS(dir pathalg.LocalDir) (fs.FS, io.Closer, error)
	OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (ports.RandomAccessFile, error)
	//kakera:syncclosure
	//kakera:borrowed
	WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) error
}

type RelocateTaskFilter struct {
	States    []task.TaskStateKind
	Protocols []task.Protocol
	Category  algebraic.Option[task.CategoryName]
	Tags      []task.TagName
	Offset    int
	Limit     int
}

type RelocateTaskBackend interface {
	SearchTasks(ctx context.Context, filter RelocateTaskFilter) ([]*task.Task, error)
	GetTask(ctx context.Context, id task.TaskID) (*task.Task, error)
	MoveLocation(ctx context.Context, id task.TaskID, dir string, autoResume, resume bool) (*task.Task, error)
}

type RelocateEventSubscriber interface {
	Subscribe(ctx context.Context) (*events.SystemSubscription, error)
}

type RelocateStore interface {
	InsertRelocateHistory(ctx context.Context, rec RelocateHistoryRecord) error
	ListRelocateHistory(ctx context.Context, filter RelocateHistoryFilter) (RelocateHistoryPage, error)
	PruneRelocateHistory(ctx context.Context, cutoff time.Time) (int64, error)
}
