package task

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
)

var ErrInvalidTask = errors.New("task: invalid task")

const UnknownLength int64 = -1

type Task struct {
	ID              TaskID
	Protocol        Protocol
	State           TaskStateKind
	FinalizingPhase FinalizingPhase
	QueueOrder      int64

	Name     string
	URIs     []string
	InfoHash algebraic.Option[InfoHash]
	MetaBlob []byte

	TempDir   algebraic.Option[pathalg.LocalDir]
	TargetDir pathalg.LocalDir

	Options option.TaskOptions

	Category algebraic.Option[CategoryName]
	Tags     []TagName

	Files    []TaskFile
	Progress TaskProgress
	Metrics  TaskLiveMetrics

	ErrorKind    ErrorKind
	ErrorMessage string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	CompletedAt  algebraic.Option[time.Time]
}

type TaskFile struct {
	Index           int
	RelPath         pathalg.LocalRootedDest
	Length          int64
	CompletedLength int64
	Selected        bool
	Priority        int
}

type TaskProgress struct {
	TotalLength     int64
	CompletedLength int64
	UploadedLength  int64

	Segments     interval.Set
	Bitfield     []byte
	PieceLength  int64
	NumPieces    int
	ETag         string
	LastModified string
	AcceptRanges bool
}

type TaskLiveMetrics struct {
	DownloadSpeed        int64
	UploadSpeed          int64
	Connections          int
	NumSeeders           int
	FileCompletedLengths []int64
	VerifiedLength       int64
}

func (p TaskProgress) Clone() TaskProgress {
	out := p
	out.Bitfield = cloneBytes(p.Bitfield)
	return out
}

func (p TaskProgress) Validate() error {
	switch {
	case p.TotalLength < UnknownLength:
		return fmt.Errorf("%w: total length %d", ErrInvalidTask, p.TotalLength)
	case p.CompletedLength < 0 || p.UploadedLength < 0:
		return fmt.Errorf("%w: negative completed/uploaded length", ErrInvalidTask)
	case p.TotalLength >= 0 && p.CompletedLength > p.TotalLength:
		return fmt.Errorf("%w: completed length %d exceeds total %d", ErrInvalidTask, p.CompletedLength, p.TotalLength)
	case p.PieceLength < 0 || p.NumPieces < 0:
		return fmt.Errorf("%w: negative piece geometry", ErrInvalidTask)
	case p.NumPieces > 0 && len(p.Bitfield) != (p.NumPieces+7)/8:
		return fmt.Errorf("%w: bitfield length %d does not match %d pieces", ErrInvalidTask, len(p.Bitfield), p.NumPieces)
	}
	if p.TotalLength >= 0 {
		for _, r := range p.Segments.Ranges() {
			if r.End > p.TotalLength {
				return fmt.Errorf("%w: segment [%d, %d) exceeds total length %d", ErrInvalidTask, r.Start, r.End, p.TotalLength)
			}
		}
	}
	return nil
}

func (m TaskLiveMetrics) Clone() TaskLiveMetrics {
	out := m
	out.FileCompletedLengths = slices.Clone(m.FileCompletedLengths)
	return out
}

func (m TaskLiveMetrics) IsZero() bool {
	return m.DownloadSpeed == 0 &&
		m.UploadSpeed == 0 &&
		m.Connections == 0 &&
		m.NumSeeders == 0 &&
		len(m.FileCompletedLengths) == 0 &&
		m.VerifiedLength == 0
}

func (m TaskLiveMetrics) Validate(fileCount int, state TaskStateKind) error {
	switch {
	case fileCount < 0:
		return fmt.Errorf("%w: negative file count %d", ErrInvalidTask, fileCount)
	case m.DownloadSpeed < 0 || m.UploadSpeed < 0 || m.Connections < 0 || m.NumSeeders < 0:
		return fmt.Errorf("%w: negative transient metric", ErrInvalidTask)
	case m.VerifiedLength < 0:
		return fmt.Errorf("%w: negative verified length %d", ErrInvalidTask, m.VerifiedLength)
	case len(m.FileCompletedLengths) > 0 && len(m.FileCompletedLengths) != fileCount:
		return fmt.Errorf(
			"%w: file completed lengths count %d does not match files count %d",
			ErrInvalidTask, len(m.FileCompletedLengths), fileCount,
		)
	case m.VerifiedLength > 0 && state != StateVerifying:
		return fmt.Errorf(
			"%w: verified length %d is only valid in state %s (got %s)",
			ErrInvalidTask, m.VerifiedLength, StateVerifying, state,
		)
	}
	for i, n := range m.FileCompletedLengths {
		if n < 0 {
			return fmt.Errorf("%w: negative file completed length at index %d: %d", ErrInvalidTask, i, n)
		}
	}
	return nil
}

func (f TaskFile) Validate() error {
	switch {
	case f.Index < 0:
		return fmt.Errorf("%w: file index %d must be >= 0", ErrInvalidTask, f.Index)
	case !f.RelPath.IsValid():
		return fmt.Errorf("%w: file %d has invalid relative path", ErrInvalidTask, f.Index)
	case f.Length < UnknownLength || f.CompletedLength < 0:
		return fmt.Errorf("%w: file %d has invalid length", ErrInvalidTask, f.Index)
	case f.Length >= 0 && f.CompletedLength > f.Length:
		return fmt.Errorf("%w: file %d completed length exceeds length", ErrInvalidTask, f.Index)
	case f.Priority < FilePriorityMinAllowed || f.Priority > FilePriorityMaxAllowed:
		return fmt.Errorf("%w: file %d priority %d out of range [%d, %d]",
			ErrInvalidTask, f.Index, f.Priority, FilePriorityMinAllowed, FilePriorityMaxAllowed)
	default:
		return nil
	}
}

func (t Task) Validate() error {
	if err := t.validateIdentity(); err != nil {
		return err
	}
	if !t.TargetDir.IsValid() {
		return fmt.Errorf("%w: invalid target dir", ErrInvalidTask)
	}
	if d, ok := t.TempDir.Get(); ok && (!d.IsValid() || d.Flavor() != t.TargetDir.Flavor()) {
		return fmt.Errorf("%w: invalid temp dir or flavor mismatch", ErrInvalidTask)
	}
	if err := t.Options.Validate(); err != nil {
		return fmt.Errorf("%w: options: %w", ErrInvalidTask, err)
	}
	if err := t.validateTaxonomy(); err != nil {
		return err
	}
	if err := t.validateFiles(); err != nil {
		return err
	}
	if err := t.Progress.Validate(); err != nil {
		return err
	}
	if err := t.Metrics.Validate(len(t.Files), t.State); err != nil {
		return err
	}
	if err := t.validateError(); err != nil {
		return err
	}
	return t.validateCompletedAt()
}

func (t Task) validateError() error {
	if !t.ErrorKind.IsValid() {
		return fmt.Errorf("%w: %w", ErrInvalidTask, ErrInvalidErrorKind)
	}
	if t.State == StateError && !t.ErrorKind.IsError() {
		return fmt.Errorf("%w: error state requires non-none error kind", ErrInvalidTask)
	}
	if t.State != StateError && t.State != StateRemoved && t.ErrorKind != ErrorNone {
		return fmt.Errorf("%w: error kind %s is not valid in state %s", ErrInvalidTask, t.ErrorKind, t.State)
	}
	if t.ErrorMessage != "" && redact.Text(t.ErrorMessage) != t.ErrorMessage {
		return fmt.Errorf("%w: error message must be redacted", ErrInvalidTask)
	}
	return nil
}

func (t Task) validateCompletedAt() error {
	at, ok := t.CompletedAt.Get()
	if !ok {
		return nil
	}
	if at.IsZero() {
		return fmt.Errorf("%w: completed_at must not be zero when set", ErrInvalidTask)
	}
	if !stateAllowsCompletedAt(t.State) {
		return fmt.Errorf("%w: completed_at set for state %s", ErrInvalidTask, t.State)
	}
	return nil
}

func stateAllowsCompletedAt(s TaskStateKind) bool {
	switch s {
	case StateCompleted, StateSeeding, StatePaused, StateError, StateRemoved, StatePending, StateVerifying:
		return true
	case StateResolving, StateActive, StateFinalizing:
		return false
	default:
		return false
	}
}

func (t Task) validateIdentity() error {
	switch {
	case !t.ID.IsValid():
		return fmt.Errorf("%w: %w", ErrInvalidTask, ErrInvalidTaskID)
	case !t.Protocol.IsValid():
		return fmt.Errorf("%w: %w", ErrInvalidTask, ErrInvalidProtocol)
	case !t.State.IsValid():
		return fmt.Errorf("%w: %w", ErrInvalidTask, ErrInvalidTaskState)
	case !t.FinalizingPhase.IsValid():
		return fmt.Errorf("%w: %w", ErrInvalidTask, ErrInvalidFinalizingPhase)
	case t.Protocol == ProtocolBitTorrent && t.InfoHash.IsNone() && len(t.URIs) == 0 && len(t.MetaBlob) == 0:
		return fmt.Errorf("%w: bittorrent task needs an info-hash, magnet URI, or metadata", ErrInvalidTask)
	case t.Protocol != ProtocolBitTorrent && len(t.URIs) == 0:
		return fmt.Errorf("%w: %s task needs at least one URI", ErrInvalidTask, t.Protocol)
	}
	if h, ok := t.InfoHash.Get(); ok && !h.IsValid() {
		return fmt.Errorf("%w: %w", ErrInvalidTask, ErrInvalidInfoHash)
	}
	return nil
}

func (t Task) validateTaxonomy() error {
	if cat, ok := t.Category.Get(); ok && !cat.IsValid() {
		return fmt.Errorf("%w: %w", ErrInvalidTask, ErrInvalidCategoryName)
	}
	if len(t.Tags) > MaxTagsPerTask {
		return fmt.Errorf("%w: %w: got %d, max %d", ErrInvalidTask, ErrTooManyTags, len(t.Tags), MaxTagsPerTask)
	}
	if len(t.Tags) == 0 {
		return nil
	}
	seen := make(map[TagName]struct{}, len(t.Tags))
	for i, tag := range t.Tags {
		if !tag.IsValid() {
			return fmt.Errorf("%w: %w at index %d", ErrInvalidTask, ErrInvalidTagName, i)
		}
		if _, dup := seen[tag]; dup {
			return fmt.Errorf("%w: %w: duplicate tag %q", ErrInvalidTask, ErrInvalidTagName, tag.String())
		}
		seen[tag] = struct{}{}
	}
	return nil
}

func (t Task) validateFiles() error {
	for i, f := range t.Files {
		if err := f.Validate(); err != nil {
			return err
		}
		if f.Index != i {
			return fmt.Errorf("%w: file indices must be contiguous from 0 (got %d at position %d)", ErrInvalidTask, f.Index, i)
		}
		if f.RelPath.Flavor() != t.TargetDir.Flavor() {
			return fmt.Errorf("%w: file %d path flavor mismatch", ErrInvalidTask, f.Index)
		}
	}
	return nil
}

func (t Task) Clone() Task {
	out := t
	out.URIs = cloneStrings(t.URIs)
	out.MetaBlob = cloneBytes(t.MetaBlob)
	out.Options = t.Options.Clone()
	out.Tags = slices.Clone(t.Tags)
	if t.Files != nil {
		out.Files = slices.Clone(t.Files)
	}
	out.Progress = t.Progress.Clone()
	out.Metrics = t.Metrics.Clone()
	return out
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return slices.Clone(b)
}

func cloneStrings(s []string) []string {
	if s == nil {
		return nil
	}
	return slices.Clone(s)
}
