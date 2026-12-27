package ports

import (
	"context"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

type ResolvedMetadata struct {
	Name          string
	TotalLength   int64
	Files         []task.TaskFile
	ETag          string
	LastModified  string
	AcceptRanges  bool
	ResetProgress bool
	MetaBlob      []byte
}

func (m ResolvedMetadata) Clone() ResolvedMetadata {
	out := m
	if m.Files != nil {
		out.Files = slices.Clone(m.Files)
	}
	if m.MetaBlob != nil {
		out.MetaBlob = slices.Clone(m.MetaBlob)
	}
	return out
}

type PeerInfo struct {
	PeerID        string
	IP            string
	Port          int
	Bitfield      string
	AmChoking     bool
	PeerChoking   bool
	Seeder        bool
	DownloadSpeed int64
	UploadSpeed   int64
}

type ServerInfo struct {
	URI           string
	CurrentURI    string
	DownloadSpeed int64
}

type ServerStatsProvider interface {
	Servers() []ServerInfo
}

//kakera:failclosed
type TrackerStatus uint8

const (
	TrackerStatusInvalid TrackerStatus = iota
	TrackerStatusDisabled
	TrackerStatusNotContacted
	TrackerStatusWorking
	TrackerStatusUpdating
	TrackerStatusNotWorking
)

func AllTrackerStatuses() []TrackerStatus {
	return []TrackerStatus{
		TrackerStatusDisabled,
		TrackerStatusNotContacted,
		TrackerStatusWorking,
		TrackerStatusUpdating,
		TrackerStatusNotWorking,
	}
}

func (s TrackerStatus) IsValid() bool {
	switch s {
	case TrackerStatusDisabled, TrackerStatusNotContacted, TrackerStatusWorking, TrackerStatusUpdating, TrackerStatusNotWorking:
		return true
	default:
		return false
	}
}

func (s TrackerStatus) String() string {
	switch s {
	case TrackerStatusDisabled:
		return "disabled"
	case TrackerStatusNotContacted:
		return "not-contacted"
	case TrackerStatusWorking:
		return "working"
	case TrackerStatusUpdating:
		return "updating"
	case TrackerStatusNotWorking:
		return "not-working"
	default:
		return "invalid"
	}
}

type TrackerInfo struct {
	URL             string
	Tier            int
	Status          TrackerStatus
	NumPeers        int
	NumSeeds        int // -1 when unknown
	NumLeeches      int // -1 when unknown
	NumDownloaded   int // -1 when unknown
	Message         string
	LastAnnounceAt  time.Time
	NextAnnounceAt  time.Time
	AnnounceSuccess bool
}

func (ti TrackerInfo) Redacted() TrackerInfo {
	out := ti
	out.URL = redact.TrackerURL(ti.URL)
	out.Message = redact.Text(ti.Message)
	return out
}

type TrackerStatsProvider interface {
	Trackers() []TrackerInfo
}

type ReannounceableSession interface {
	Reannounce(ctx context.Context) error
}

// LiveStoppableSession 由支持直播录制的 ProtocolSession 实现。
// FinishRecording 通知会话停止拉取新分片、刷盘已录数据并经由既有 OnCompleted() 走完 Finalizer 交付。
// 实现必须非阻塞或受 ctx 控制，不可同步回调 OnMetadataResolved。
type LiveStoppableSession interface {
	FinishRecording(ctx context.Context) error
}

// FinalizedAwareSession is mandatory for seeding-capable ProtocolSessions.
// Because the scheduler suppresses OnError during StateFinalizing, OnFinalized MUST return a non-nil error if the
// session already errored/stopped so the scheduler transitions it to StateError.
// Implementations MUST be non-blocking and never perform I/O or call SessionCallbacks.OnMetadataResolved synchronously.
type FinalizedAwareSession interface {
	OnFinalized(finalFiles []task.TaskFile) error
}

type SessionCallbacks interface {
	OnMetadataResolved(ctx context.Context, meta ResolvedMetadata) error
	OnProgress(progress task.TaskProgress, metrics task.TaskLiveMetrics)
	OnStateHint(state task.TaskStateKind)
	OnCompleted()
	OnError(kind task.ErrorKind, err error)
}

type SessionUpdate struct {
	Options        option.EffectiveTaskOptions
	URIs           algebraic.Option[[]string]
	FilePriorities algebraic.Option[[]int] // 0-indexed (aligned with Task.Files[i].Index).
}

type ProtocolSession interface {
	Pause(ctx context.Context) error
	Cancel(ctx context.Context) error
	UpdateOptions(update SessionUpdate) error
	Snapshot() (task.TaskProgress, task.TaskLiveMetrics)
	Peers() []PeerInfo
}

type RateLimiter interface {
	WaitN(ctx context.Context, n int64) error
}

type GlobalDownloadLimiterAwareEngine interface {
	SetGlobalDownloadLimiter(lim RateLimiter) error
}

type GlobalUploadLimitAwareEngine interface {
	SetGlobalUploadLimit(bps int64) error
}

type OptionalProtocolEngine interface {
	IsEnabled() bool
}

type TaskArtifactCleaner interface {
	CleanupTaskArtifacts(ctx context.Context, t *task.Task) error
}

type ProtocolEngine interface {
	Protocol() task.Protocol
	CanHandle(uri string) bool
	Start(ctx context.Context, t *task.Task, opts option.EffectiveTaskOptions, cb SessionCallbacks) (ProtocolSession, error)
}
