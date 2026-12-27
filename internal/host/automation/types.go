package automation

import (
	"encoding"
	"fmt"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

var (
	_ encoding.TextAppender    = WatchOnCompletedInvalid
	_ encoding.TextMarshaler   = WatchOnCompletedInvalid
	_ encoding.TextUnmarshaler = (*WatchOnSuccess)(nil)
	_ encoding.TextAppender    = WatchOnErrorInvalid
	_ encoding.TextMarshaler   = WatchOnErrorInvalid
	_ encoding.TextUnmarshaler = (*WatchOnError)(nil)
	_ encoding.TextAppender    = WatchFileKindInvalid
	_ encoding.TextMarshaler   = WatchFileKindInvalid
	_ encoding.TextUnmarshaler = (*WatchFileKind)(nil)
	_ encoding.TextAppender    = WatchResultStatusInvalid
	_ encoding.TextMarshaler   = WatchResultStatusInvalid
	_ encoding.TextUnmarshaler = (*WatchResultStatus)(nil)
	_ encoding.TextAppender    = RSSItemStatusInvalid
	_ encoding.TextMarshaler   = RSSItemStatusInvalid
	_ encoding.TextUnmarshaler = (*RSSItemStatus)(nil)
	_ encoding.TextAppender    = RSSMatchFieldInvalid
	_ encoding.TextMarshaler   = RSSMatchFieldInvalid
	_ encoding.TextUnmarshaler = (*RSSMatchField)(nil)
)

const (
	DefaultWatchPollInterval = 10 * time.Second
	MinWatchPollInterval     = time.Second
	DefaultWatchSettleDelay  = 2 * time.Second
	DefaultWatchMaxFileSize  = int64(10 << 20)
	MaxWatchFileSizeLimit    = int64(32 << 20)
	MaxWatchRecursiveDepth   = 4
	MaxWatchListEntries      = 500
)

// DefaultWatchPatterns returns the default watched file extensions.
func DefaultWatchPatterns() []string {
	return []string{".torrent", ".magnet", ".urls", ".txt"}
}

//kakera:failclosed
type WatchOnSuccess uint8

const (
	// WatchOnCompletedInvalid is the fail-closed zero value of WatchOnSuccess.
	WatchOnCompletedInvalid WatchOnSuccess = iota
	WatchOnSuccessRename
	WatchOnSuccessMove
	WatchOnSuccessDelete
	WatchOnSuccessKeep
)

func AllWatchOnSuccess() []WatchOnSuccess {
	return []WatchOnSuccess{
		WatchOnSuccessRename,
		WatchOnSuccessMove,
		WatchOnSuccessDelete,
		WatchOnSuccessKeep,
	}
}

func (a WatchOnSuccess) IsValid() bool {
	switch a {
	case WatchOnSuccessRename, WatchOnSuccessMove, WatchOnSuccessDelete, WatchOnSuccessKeep:
		return true
	case WatchOnCompletedInvalid:
		return false
	default:
		return false
	}
}

func (a WatchOnSuccess) String() string {
	switch a {
	case WatchOnSuccessRename:
		return "rename"
	case WatchOnSuccessMove:
		return "move"
	case WatchOnSuccessDelete:
		return "delete"
	case WatchOnSuccessKeep:
		return "keep"
	case WatchOnCompletedInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func ParseWatchOnSuccess(raw string) (WatchOnSuccess, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "rename":
		return WatchOnSuccessRename, nil
	case "move":
		return WatchOnSuccessMove, nil
	case "delete":
		return WatchOnSuccessDelete, nil
	case "keep":
		return WatchOnSuccessKeep, nil
	default:
		return WatchOnCompletedInvalid, fmt.Errorf("%w: invalid watch on_success action %q", ErrInvalidArgument, redact.Text(raw))
	}
}

func (a WatchOnSuccess) AppendText(b []byte) ([]byte, error) {
	if !a.IsValid() {
		return b, fmt.Errorf("%w: invalid watch on_success %d", ErrInvalidArgument, uint8(a))
	}
	return append(b, a.String()...), nil
}

func (a WatchOnSuccess) MarshalText() ([]byte, error) {
	return a.AppendText(nil)
}

func (a *WatchOnSuccess) UnmarshalText(text []byte) error {
	if a == nil {
		return fmt.Errorf("%w: nil WatchOnSuccess receiver", ErrInvalidArgument)
	}
	parsed, err := ParseWatchOnSuccess(string(text))
	*a = parsed
	return err
}

//kakera:failclosed
type WatchOnError uint8

const (
	WatchOnErrorInvalid WatchOnError = iota
	WatchOnErrorRename
	WatchOnErrorMove
	WatchOnErrorKeep
)

func AllWatchOnError() []WatchOnError {
	return []WatchOnError{
		WatchOnErrorRename,
		WatchOnErrorMove,
		WatchOnErrorKeep,
	}
}

func (a WatchOnError) IsValid() bool {
	switch a {
	case WatchOnErrorRename, WatchOnErrorMove, WatchOnErrorKeep:
		return true
	case WatchOnErrorInvalid:
		return false
	default:
		return false
	}
}

func (a WatchOnError) String() string {
	switch a {
	case WatchOnErrorRename:
		return "rename"
	case WatchOnErrorMove:
		return "move"
	case WatchOnErrorKeep:
		return "keep"
	case WatchOnErrorInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func ParseWatchOnError(raw string) (WatchOnError, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "rename":
		return WatchOnErrorRename, nil
	case "move":
		return WatchOnErrorMove, nil
	case "keep":
		return WatchOnErrorKeep, nil
	default:
		return WatchOnErrorInvalid, fmt.Errorf("%w: invalid watch on_error action %q", ErrInvalidArgument, redact.Text(raw))
	}
}

func (a WatchOnError) AppendText(b []byte) ([]byte, error) {
	if !a.IsValid() {
		return b, fmt.Errorf("%w: invalid watch on_error %d", ErrInvalidArgument, uint8(a))
	}
	return append(b, a.String()...), nil
}

func (a WatchOnError) MarshalText() ([]byte, error) {
	return a.AppendText(nil)
}

func (a *WatchOnError) UnmarshalText(text []byte) error {
	if a == nil {
		return fmt.Errorf("%w: nil WatchOnError receiver", ErrInvalidArgument)
	}
	parsed, err := ParseWatchOnError(string(text))
	*a = parsed
	return err
}

//kakera:failclosed
type WatchFileKind uint8

const (
	WatchFileKindInvalid WatchFileKind = iota
	WatchFileKindTorrent
	WatchFileKindMagnet
	WatchFileKindURLs
)

func AllWatchFileKinds() []WatchFileKind {
	return []WatchFileKind{
		WatchFileKindTorrent,
		WatchFileKindMagnet,
		WatchFileKindURLs,
	}
}

func (k WatchFileKind) IsValid() bool {
	switch k {
	case WatchFileKindTorrent, WatchFileKindMagnet, WatchFileKindURLs:
		return true
	case WatchFileKindInvalid:
		return false
	default:
		return false
	}
}

func (k WatchFileKind) String() string {
	switch k {
	case WatchFileKindTorrent:
		return "torrent"
	case WatchFileKindMagnet:
		return "magnet"
	case WatchFileKindURLs:
		return "urls"
	case WatchFileKindInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func ParseWatchFileKind(raw string) (WatchFileKind, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "torrent":
		return WatchFileKindTorrent, nil
	case "magnet":
		return WatchFileKindMagnet, nil
	case "urls":
		return WatchFileKindURLs, nil
	default:
		return WatchFileKindInvalid, fmt.Errorf("%w: invalid watch file kind %q", ErrInvalidArgument, redact.Text(raw))
	}
}

func (k WatchFileKind) AppendText(b []byte) ([]byte, error) {
	if !k.IsValid() {
		return b, fmt.Errorf("%w: invalid watch file kind %d", ErrInvalidArgument, uint8(k))
	}
	return append(b, k.String()...), nil
}

func (k WatchFileKind) MarshalText() ([]byte, error) {
	return k.AppendText(nil)
}

func (k *WatchFileKind) UnmarshalText(text []byte) error {
	if k == nil {
		return fmt.Errorf("%w: nil WatchFileKind receiver", ErrInvalidArgument)
	}
	parsed, err := ParseWatchFileKind(string(text))
	*k = parsed
	return err
}

//kakera:failclosed
type WatchResultStatus uint8

const (
	WatchResultStatusInvalid WatchResultStatus = iota
	WatchResultStatusEnqueued
	WatchResultStatusDuplicate
	WatchResultStatusPartial
	WatchResultStatusError
)

func AllWatchResultStatuses() []WatchResultStatus {
	return []WatchResultStatus{
		WatchResultStatusEnqueued,
		WatchResultStatusDuplicate,
		WatchResultStatusPartial,
		WatchResultStatusError,
	}
}

func (s WatchResultStatus) IsValid() bool {
	switch s {
	case WatchResultStatusEnqueued, WatchResultStatusDuplicate, WatchResultStatusPartial, WatchResultStatusError:
		return true
	case WatchResultStatusInvalid:
		return false
	default:
		return false
	}
}

func (s WatchResultStatus) String() string {
	switch s {
	case WatchResultStatusEnqueued:
		return "enqueued"
	case WatchResultStatusDuplicate:
		return "duplicate"
	case WatchResultStatusPartial:
		return "partial"
	case WatchResultStatusError:
		return "error"
	case WatchResultStatusInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func ParseWatchResultStatus(raw string) (WatchResultStatus, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "enqueued":
		return WatchResultStatusEnqueued, nil
	case "duplicate":
		return WatchResultStatusDuplicate, nil
	case "partial":
		return WatchResultStatusPartial, nil
	case "error":
		return WatchResultStatusError, nil
	default:
		return WatchResultStatusInvalid, fmt.Errorf("%w: invalid watch result status %q", ErrInvalidArgument, redact.Text(raw))
	}
}

func (s WatchResultStatus) AppendText(b []byte) ([]byte, error) {
	if !s.IsValid() {
		return b, fmt.Errorf("%w: invalid watch result status %d", ErrInvalidArgument, uint8(s))
	}
	return append(b, s.String()...), nil
}

func (s WatchResultStatus) MarshalText() ([]byte, error) {
	return s.AppendText(nil)
}

func (s *WatchResultStatus) UnmarshalText(text []byte) error {
	if s == nil {
		return fmt.Errorf("%w: nil WatchResultStatus receiver", ErrInvalidArgument)
	}
	parsed, err := ParseWatchResultStatus(string(text))
	*s = parsed
	return err
}

//kakera:failclosed
type RSSItemStatus uint8

const (
	RSSItemStatusInvalid RSSItemStatus = iota
	RSSItemStatusSeeded
	RSSItemStatusEnqueued
	RSSItemStatusDuplicate
	RSSItemStatusEpisodeDup
	RSSItemStatusFiltered
	RSSItemStatusError
)

func AllRSSItemStatuses() []RSSItemStatus {
	return []RSSItemStatus{
		RSSItemStatusSeeded,
		RSSItemStatusEnqueued,
		RSSItemStatusDuplicate,
		RSSItemStatusEpisodeDup,
		RSSItemStatusFiltered,
		RSSItemStatusError,
	}
}

func (s RSSItemStatus) IsValid() bool {
	switch s {
	case RSSItemStatusSeeded, RSSItemStatusEnqueued, RSSItemStatusDuplicate,
		RSSItemStatusEpisodeDup, RSSItemStatusFiltered, RSSItemStatusError:
		return true
	case RSSItemStatusInvalid:
		return false
	default:
		return false
	}
}

func (s RSSItemStatus) String() string {
	switch s {
	case RSSItemStatusSeeded:
		return "seeded"
	case RSSItemStatusEnqueued:
		return "enqueued"
	case RSSItemStatusDuplicate:
		return "duplicate"
	case RSSItemStatusEpisodeDup:
		return "episode_dup"
	case RSSItemStatusFiltered:
		return "filtered"
	case RSSItemStatusError:
		return "error"
	case RSSItemStatusInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func ParseRSSItemStatus(raw string) (RSSItemStatus, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "seeded":
		return RSSItemStatusSeeded, nil
	case "enqueued":
		return RSSItemStatusEnqueued, nil
	case "duplicate":
		return RSSItemStatusDuplicate, nil
	case "episode_dup":
		return RSSItemStatusEpisodeDup, nil
	case "filtered":
		return RSSItemStatusFiltered, nil
	case "error":
		return RSSItemStatusError, nil
	default:
		return RSSItemStatusInvalid, fmt.Errorf("%w: invalid rss item status %q", ErrInvalidArgument, redact.Text(raw))
	}
}

func (s RSSItemStatus) AppendText(b []byte) ([]byte, error) {
	if !s.IsValid() {
		return b, fmt.Errorf("%w: invalid rss item status %d", ErrInvalidArgument, uint8(s))
	}
	return append(b, s.String()...), nil
}

func (s RSSItemStatus) MarshalText() ([]byte, error) {
	return s.AppendText(nil)
}

func (s *RSSItemStatus) UnmarshalText(text []byte) error {
	if s == nil {
		return fmt.Errorf("%w: nil RSSItemStatus receiver", ErrInvalidArgument)
	}
	parsed, err := ParseRSSItemStatus(string(text))
	*s = parsed
	return err
}

//kakera:failclosed
type RSSMatchField uint8

const (
	RSSMatchFieldInvalid RSSMatchField = iota
	RSSMatchFieldTitle
	RSSMatchFieldDescription
	RSSMatchFieldCategory
	RSSMatchFieldLink
)

func AllRSSMatchFields() []RSSMatchField {
	return []RSSMatchField{
		RSSMatchFieldTitle,
		RSSMatchFieldDescription,
		RSSMatchFieldCategory,
		RSSMatchFieldLink,
	}
}

func (f RSSMatchField) IsValid() bool {
	switch f {
	case RSSMatchFieldTitle, RSSMatchFieldDescription, RSSMatchFieldCategory, RSSMatchFieldLink:
		return true
	case RSSMatchFieldInvalid:
		return false
	default:
		return false
	}
}

func (f RSSMatchField) String() string {
	switch f {
	case RSSMatchFieldTitle:
		return "title"
	case RSSMatchFieldDescription:
		return "description"
	case RSSMatchFieldCategory:
		return "category"
	case RSSMatchFieldLink:
		return "link"
	case RSSMatchFieldInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func ParseRSSMatchField(raw string) (RSSMatchField, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "title":
		return RSSMatchFieldTitle, nil
	case "description":
		return RSSMatchFieldDescription, nil
	case "category":
		return RSSMatchFieldCategory, nil
	case "link":
		return RSSMatchFieldLink, nil
	default:
		return RSSMatchFieldInvalid, fmt.Errorf("%w: invalid rss match field %q", ErrInvalidArgument, redact.Text(raw))
	}
}

func (f RSSMatchField) AppendText(b []byte) ([]byte, error) {
	if !f.IsValid() {
		return b, fmt.Errorf("%w: invalid rss match field %d", ErrInvalidArgument, uint8(f))
	}
	return append(b, f.String()...), nil
}

func (f RSSMatchField) MarshalText() ([]byte, error) {
	return f.AppendText(nil)
}

func (f *RSSMatchField) UnmarshalText(text []byte) error {
	if f == nil {
		return fmt.Errorf("%w: nil RSSMatchField receiver", ErrInvalidArgument)
	}
	parsed, err := ParseRSSMatchField(string(text))
	*f = parsed
	return err
}

type WatchDirConfig struct {
	ID                   string
	Dir                  pathalg.LocalDir
	Enabled              bool
	Recursive            bool
	MapSubdirsToCategory bool
	AutoCreateCategory   bool
	Category             algebraic.Option[task.CategoryName]
	Tags                 []task.TagName
	SaveDir              string
	Paused               bool
	OnSuccess            WatchOnSuccess
	OnError              WatchOnError
	Patterns             []string
}

type WatchControllerConfig struct {
	Enabled      bool
	PollInterval algebraic.Duration
	SettleDelay  algebraic.Duration
	MaxFileSize  option.ByteSize
	Dirs         []WatchDirConfig
	Clock        WatchClock
	FS           WatchFS
	Enqueuer     TaskEnqueuer
	Store        WatchStore
	Logger       WatchLogger
}

type WatchHistoryRecord struct {
	ID             int64
	WatchID        string
	RelPath        string
	ContentSHA256  string
	FileSize       int64
	FileModTime    time.Time
	Kind           WatchFileKind
	Status         WatchResultStatus
	EnqueuedCount  int
	DuplicateCount int
	ErrorCount     int
	TaskIDs        []task.TaskID
	Category       string
	ErrorMessage   string
	ProcessedAt    time.Time
}

type WatchHistoryFilter struct {
	WatchID string
	Status  WatchResultStatus
	Limit   int
	Offset  int
}

type WatchHistoryPage struct {
	Items []WatchHistoryRecord
	Total int64
}

type WatchMetricsSnapshot struct {
	ActiveDirs          int
	ScansTotal          uint64
	FilesEnqueuedTotal  uint64
	FilesDuplicateTotal uint64
	FilesPartialTotal   uint64
	FilesErrorTotal     uint64
}

type WatchDirStatus struct {
	ID                   string
	Path                 string
	Enabled              bool
	Recursive            bool
	MapSubdirsToCategory bool
	AutoCreateCategory   bool
	Category             string
	Tags                 []string
	SaveDir              string
	Paused               bool
	OnSuccess            WatchOnSuccess
	OnError              WatchOnError
	Patterns             []string
	PendingSettleCount   int
	LastScanAt           time.Time
	LastError            string
	ScansTotal           uint64
	EnqueuedTotal        uint64
	DuplicateTotal       uint64
	PartialTotal         uint64
	ErrorTotal           uint64
}

type WatchStatusSnapshot struct {
	Enabled      bool
	Running      bool
	PollInterval algebraic.Duration
	SettleDelay  algebraic.Duration
	MaxFileSize  int64
	LastScanAt   time.Time
	Dirs         []WatchDirStatus
}

type WatchDirScanSummary struct {
	WatchID        string
	ScannedFiles   int
	PendingSettle  int
	EnqueuedFiles  int
	DuplicateFiles int
	PartialFiles   int
	ErrorFiles     int
	EnqueuedTasks  int
	TaskIDs        []task.TaskID
	ErrorMessage   string
}

type WatchScanSummary struct {
	StartedAt      time.Time
	FinishedAt     time.Time
	DirsScanned    int
	ScannedFiles   int
	PendingSettle  int
	EnqueuedFiles  int
	DuplicateFiles int
	PartialFiles   int
	ErrorFiles     int
	EnqueuedTasks  int
	TaskIDs        []task.TaskID
	Dirs           []WatchDirScanSummary
}
