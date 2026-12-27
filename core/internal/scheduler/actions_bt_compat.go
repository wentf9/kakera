package scheduler

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type (
	trackerLookupResult struct {
		provider ports.TrackerStatsProvider
		state    task.TaskStateKind
		metaBlob []byte
		uris     []string
		err      error
	}
	reqGetTrackers struct {
		ctx   context.Context
		gid   task.GID
		reply chan trackerLookupResult
	}
	reannounceSessionResult struct {
		sess ports.ReannounceableSession
		err  error
	}
	ctrlReannounce struct {
		ctx   context.Context
		gid   task.GID
		reply chan reannounceSessionResult
	}
)

func (reqGetTrackers) isSchedReq()  {}
func (ctrlReannounce) isSchedCtrl() {}

func (s *Scheduler) GetTrackers(ctx context.Context, gid task.GID) ([]ports.TrackerInfo, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	res, err := sendReqVal(ctx, s, func(reply chan trackerLookupResult) schedReq {
		return reqGetTrackers{ctx: ctx, gid: gid, reply: reply}
	})
	if err := firstErr(err, res.err); err != nil {
		return nil, err
	}
	if res.provider != nil {
		return sanitizeTrackerInfos(res.provider.Trackers()), nil
	}
	if !res.state.IsValid() {
		return []ports.TrackerInfo{}, nil
	}
	return extractStaticTrackers(res.state, res.metaBlob, res.uris), nil
}

func (s *Scheduler) Reannounce(ctx context.Context, gid task.GID) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	res, err := sendCtrlVal(ctx, s, func(reply chan reannounceSessionResult) schedCtrl {
		return ctrlReannounce{ctx: ctx, gid: gid, reply: reply}
	})
	if err := firstErr(err, res.err); err != nil {
		return err
	}
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	return s.invokeSessionReannounce(ctx, res.sess)
}

func (s *Scheduler) invokeSessionReannounce(ctx context.Context, sess ports.ReannounceableSession) error {
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	bridgeDone := make(chan struct{})
	stopBridge := context.AfterFunc(s.timerCtx, func() {
		defer close(bridgeDone)
		cancel()
	})
	defer func() {
		if !stopBridge() {
			<-bridgeDone
		}
	}()

	if err := sess.Reannounce(callCtx); err != nil {
		if s.closing.Load() && ctx.Err() == nil && errors.Is(err, context.Canceled) {
			return ErrSchedulerClosed
		}
		return err
	}
	return nil
}

func (s *Scheduler) handleGetTrackers(ctx context.Context, gid task.GID) trackerLookupResult {
	if id, ok := s.byGID[gid]; ok {
		if entry, exists := s.tasks[id]; exists {
			if entry.task.Protocol != task.ProtocolBitTorrent {
				return trackerLookupResult{}
			}
			if entry.session != nil {
				if tp, ok := entry.session.(ports.TrackerStatsProvider); ok {
					return trackerLookupResult{provider: tp}
				}
			}
			return trackerLookupResult{
				state:    entry.task.State,
				metaBlob: slices.Clone(entry.task.MetaBlob),
				uris:     slices.Clone(entry.task.URIs),
			}
		}
	}
	loaded, err := s.cfg.repo.GetTaskByGID(ctx, gid)
	if err != nil {
		return trackerLookupResult{err: mapRepoErr(err)}
	}
	if loaded.Protocol != task.ProtocolBitTorrent {
		return trackerLookupResult{}
	}
	return trackerLookupResult{
		state:    loaded.State,
		metaBlob: loaded.MetaBlob,
		uris:     loaded.URIs,
	}
}

func (s *Scheduler) handleResolveReannounce(ctx context.Context, gid task.GID) reannounceSessionResult {
	if s.shuttingDown {
		return reannounceSessionResult{err: ErrSchedulerClosed}
	}
	var (
		t     *task.Task
		entry *taskEntry
	)
	if id, ok := s.byGID[gid]; ok {
		if e, exists := s.tasks[id]; exists {
			entry = e
			t = &e.task
		}
	}
	if t == nil {
		loaded, err := s.cfg.repo.GetTaskByGID(ctx, gid)
		if err != nil {
			return reannounceSessionResult{err: mapRepoErr(err)}
		}
		t = loaded
	}
	if t.Protocol != task.ProtocolBitTorrent {
		return reannounceSessionResult{
			err: fmt.Errorf("%w: reannounce requires BitTorrent task (got %s)", ErrUnsupportedProtocol, t.Protocol),
		}
	}
	if entry == nil || entry.session == nil {
		return reannounceSessionResult{
			err: fmt.Errorf("%w: task %s has no active BitTorrent session", ErrIllegalState, gid),
		}
	}
	switch entry.task.State {
	case task.StateResolving, task.StateActive, task.StateSeeding:
	case task.StatePending, task.StateVerifying, task.StateFinalizing, task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return reannounceSessionResult{
			err: fmt.Errorf("%w: cannot reannounce task %s in state %s", ErrIllegalState, gid, entry.task.State),
		}
	default:
		return reannounceSessionResult{
			err: fmt.Errorf("%w: cannot reannounce task %s in state %s", ErrIllegalState, gid, entry.task.State),
		}
	}
	reann, ok := entry.session.(ports.ReannounceableSession)
	if !ok {
		return reannounceSessionResult{
			err: fmt.Errorf("%w: task %s session does not support reannounce", ErrIllegalState, gid),
		}
	}
	return reannounceSessionResult{sess: reann}
}

func sanitizeTrackerInfos(in []ports.TrackerInfo) []ports.TrackerInfo {
	if len(in) == 0 {
		return []ports.TrackerInfo{}
	}
	out := make([]ports.TrackerInfo, len(in))
	for i, item := range in {
		out[i] = item.Redacted()
	}
	return out
}

func staticTrackerStatus(state task.TaskStateKind) ports.TrackerStatus {
	switch state {
	case task.StatePending, task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing, task.StateSeeding:
		return ports.TrackerStatusNotContacted
	case task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return ports.TrackerStatusDisabled
	default:
		return ports.TrackerStatusDisabled
	}
}

func extractStaticTrackers(state task.TaskStateKind, metaBlob []byte, uris []string) []ports.TrackerInfo {
	status := staticTrackerStatus(state)
	out := make([]ports.TrackerInfo, 0)
	seen := make(map[string]struct{})
	nextTier := 0

	appendTiers := func(tiers [][]string) {
		for _, tier := range tiers {
			added := false
			for _, rawURL := range tier {
				if rawURL == "" {
					continue
				}
				if _, dup := seen[rawURL]; dup {
					continue
				}
				seen[rawURL] = struct{}{}
				out = append(out, ports.TrackerInfo{
					URL:           redact.TrackerURL(rawURL),
					Tier:          nextTier,
					Status:        status,
					NumPeers:      0,
					NumSeeds:      -1,
					NumLeeches:    -1,
					NumDownloaded: -1,
				})
				added = true
			}
			if added {
				nextTier++
			}
		}
	}

	if len(metaBlob) > 0 {
		if meta, err := task.ParseTorrentDisplayMeta(metaBlob); err == nil {
			appendTiers(meta.AnnounceList)
		}
	}
	for _, u := range uris {
		if tiers := task.ParseMagnetTrackers(u); len(tiers) > 0 {
			appendTiers(tiers)
		}
	}
	return out
}
