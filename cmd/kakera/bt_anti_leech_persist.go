package main

import (
	"context"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
)

//kakera:opaque
//kakera:failclosed
type btAntiLeechBanStoreAdapter struct {
	valid bool
	store *sqlite.Store
}

var _ bt.AntiLeechBanStore = (*btAntiLeechBanStoreAdapter)(nil)

func newBTAntiLeechBanStoreAdapter(store *sqlite.Store) bt.AntiLeechBanStore {
	if store == nil || !store.IsValid() {
		return nil
	}
	return &btAntiLeechBanStoreAdapter{
		valid: true,
		store: store,
	}
}

func (a *btAntiLeechBanStoreAdapter) IsValid() bool {
	return a != nil && a.valid && a.store != nil && a.store.IsValid()
}

func (a *btAntiLeechBanStoreAdapter) ListActiveBans(
	ctx context.Context,
	now time.Time,
	limit int,
) ([]bt.AntiLeechBanEntry, error) {
	if !a.IsValid() {
		return nil, sqlite.ErrStoreClosed
	}
	records, err := a.store.ListActiveBTAntiLeechBans(ctx, now, limit)
	if err != nil {
		return nil, err
	}
	out := make([]bt.AntiLeechBanEntry, len(records))
	for i, rec := range records {
		out[i] = bt.AntiLeechBanEntry{
			Prefix:        rec.Prefix,
			Source:        bt.BanSource(rec.Source),
			Reason:        bt.BanReason(rec.Reason),
			Rule:          rec.Rule,
			PeerID:        rec.PeerID,
			ClientName:    rec.ClientName,
			InfoHash:      rec.InfoHash,
			UploadedBytes: rec.UploadedBytes,
			BannedAt:      rec.BannedAt,
			ExpiresAt:     rec.ExpiresAt,
		}
	}
	return out, nil
}

func (a *btAntiLeechBanStoreAdapter) ApplyBanBatch(
	ctx context.Context,
	batch bt.AntiLeechBanBatch,
) (int64, error) {
	if !a.IsValid() {
		return 0, sqlite.ErrStoreClosed
	}
	upserts := make([]sqlite.BTAntiLeechBanRecord, len(batch.Upserts))
	for i, entry := range batch.Upserts {
		upserts[i] = sqlite.BTAntiLeechBanRecord{
			Prefix:        entry.Prefix,
			Source:        string(entry.Source),
			Reason:        string(entry.Reason),
			Rule:          entry.Rule,
			PeerID:        entry.PeerID,
			ClientName:    entry.ClientName,
			InfoHash:      entry.InfoHash,
			UploadedBytes: entry.UploadedBytes,
			BannedAt:      entry.BannedAt,
			ExpiresAt:     entry.ExpiresAt,
		}
	}
	return a.store.ApplyBTAntiLeechBanBatch(ctx, sqlite.BTAntiLeechBanBatch{
		ClearAll:    batch.ClearAll,
		PurgeBefore: batch.PurgeBefore,
		Deletes:     slices.Clone(batch.Deletes),
		Upserts:     upserts,
	})
}

func btRuleSubscriptionsToDTO(in []bt.AntiLeechRuleSubscriptionStatus) []api.BTAntiLeechRuleSubscriptionDTO {
	out := make([]api.BTAntiLeechRuleSubscriptionDTO, len(in))
	for i, st := range in {
		out[i] = api.BTAntiLeechRuleSubscriptionDTO{
			URL:             redact.URL(st.URL),
			CIDRCount:       st.CIDRCount,
			PeerIDCount:     st.PeerIDCount,
			ClientNameCount: st.ClientNameCount,
			LastAttemptAt:   formatAPITimestamp(st.LastAttemptAt),
			LastSuccessAt:   formatAPITimestamp(st.LastSuccessAt),
			LastError:       redact.Text(st.LastError),
			NotModified:     st.NotModified,
		}
	}
	return out
}
