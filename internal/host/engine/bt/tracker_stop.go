package bt

import (
	"context"
	"encoding/binary"
	"log/slog"
	"net/url"
	"strings"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/tracker"
	trHttp "github.com/anacrolix/torrent/tracker/http"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
)

type stoppedAnnounceSnapshot struct {
	infoHash      metainfo.Hash
	peerID        torrent.PeerID
	port          uint16
	key           int32
	uploaded      int64
	downloaded    int64
	left          int64
	trackers      []string
	userAgent     string
	skipVerifyTLS bool
}

func (s *Session) fallbackStopInfoHash() metainfo.Hash {
	if ih, ok := s.taskSnapshot.InfoHash.Get(); ok {
		if raw, ok := decodeInfoHashHex20(ih.String()); ok {
			return metainfo.Hash(raw)
		}
	}
	if s.engine != nil {
		if magnetURI := s.engine.firstMagnetURI(s.taskSnapshot.URIs); magnetURI != "" {
			if spec, err := torrent.TorrentSpecFromMagnetUri(magnetURI); err == nil {
				return spec.InfoHash
			}
		}
	}
	return metainfo.Hash{}
}

func captureStoppedSnapshot(
	cl *torrent.Client,
	tor *torrent.Torrent,
	fallbackInfoHash metainfo.Hash,
	knownTrackers []string,
	completedBytes, totalLength int64,
	userAgent string,
	skipVerifyTLS bool,
) stoppedAnnounceSnapshot {
	if cl == nil || tor == nil {
		return stoppedAnnounceSnapshot{}
	}
	peerID := cl.PeerID()
	stats := tor.Stats()
	downloaded := stats.BytesReadUsefulData.Int64()
	if downloaded < 0 {
		downloaded = 0
	}
	uploaded := stats.BytesWrittenData.Int64()
	if uploaded < 0 {
		uploaded = 0
	}
	left := int64(0)
	infoHash := fallbackInfoHash
	if ihBytes, ok := resolvedTorrentInfoHashBytes(tor); ok {
		infoHash = metainfo.Hash(ihBytes)
		if totalLength > completedBytes {
			left = totalLength - completedBytes
		}
	} else {
		left = -1
	}

	allTrackers := collectUniqueTrackers(tor, knownTrackers)
	port := cl.LocalPort()
	if port < 0 || port > maxListenPort {
		port = 0
	}
	return stoppedAnnounceSnapshot{
		infoHash:      infoHash,
		peerID:        peerID,
		port:          uint16(port),
		key:           int32(binary.BigEndian.Uint32(peerID[16:20])),
		uploaded:      uploaded,
		downloaded:    downloaded,
		left:          left,
		trackers:      allTrackers,
		userAgent:     userAgent,
		skipVerifyTLS: skipVerifyTLS,
	}
}

func collectUniqueTrackers(tor *torrent.Torrent, extra []string) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(raw string) {
		u := strings.TrimSpace(raw)
		if u == "" {
			return
		}
		if _, dup := seen[u]; dup {
			return
		}
		if err := validateStopTrackerURL(u); err != nil {
			return
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	if tor != nil {
		mi := tor.Metainfo()
		for _, tier := range mi.UpvertedAnnounceList() {
			for _, u := range tier {
				add(u)
			}
		}
	}
	for _, u := range extra {
		add(u)
	}
	return out
}

func validateStopTrackerURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Host == "" {
		return ErrInvalidMagnet
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "udp", "udp4", "udp6":
		return nil
	default:
		return ErrInvalidMagnet
	}
}

func sendStoppedAnnounces(ctx context.Context, snap stoppedAnnounceSnapshot, logger *slog.Logger) {
	if len(snap.trackers) == 0 || snap.infoHash.IsZero() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}

	announceCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		announceCtx, cancel = context.WithTimeout(ctx, defaultStopAnnounceCap)
		defer cancel()
	}

	req := tracker.AnnounceRequest{
		InfoHash:   snap.infoHash,
		PeerId:     snap.peerID,
		Downloaded: snap.downloaded,
		Left:       snap.left,
		Uploaded:   snap.uploaded,
		Event:      tracker.Stopped,
		Key:        snap.key,
		NumWant:    0,
		Port:       snap.port,
	}

	_ = conc.RunWait(announceCtx, func(runCtx context.Context, n *conc.Nursery) error {
		for _, trURL := range snap.trackers {
			targetURL := trURL
			_ = n.Go(func(gCtx context.Context) error {
				announceStoppedSingle(gCtx, targetURL, req, snap.userAgent, snap.skipVerifyTLS, logger)
				return nil
			})
		}
		return nil
	})
}

func announceStoppedSingle(
	ctx context.Context,
	trackerURL string,
	req tracker.AnnounceRequest,
	userAgent string,
	skipVerifyTLS bool,
	logger *slog.Logger,
) {
	parsed, err := url.Parse(trackerURL)
	if err != nil {
		return
	}
	var trackerCompat *trackerHTTPCompatBridge
	scheme := strings.ToLower(parsed.Scheme)
	if scheme == "http" || scheme == "https" {
		trackerCompat = newTrackerHTTPCompatBridge(skipVerifyTLS)
		defer trackerCompat.Close()
	}
	httpOpts := trHttp.NewClientOpts{
		ServerName:         parsed.Hostname(),
		InsecureSkipVerify: skipVerifyTLS,
		AllowKeepAlive:     false,
	}
	if trackerCompat != nil {
		httpOpts.Proxy = trackerCompat.Proxy
		httpOpts.DialContext = trackerCompat.DialContext
	}
	tc, err := tracker.NewClient(trackerURL, tracker.NewClientOpts{
		Http:       httpOpts,
		UdpNetwork: parsed.Scheme,
		Slogger:    logger,
	})
	if err != nil {
		if logger != nil {
			logger.Debug("bt tracker stopped client init failed",
				slog.String("tracker", redact.URL(trackerURL)),
				slog.String("err", redact.Error(err)),
			)
		}
		return
	}
	defer func() { _ = tc.Close() }()

	announceOpt := tracker.AnnounceOpt{
		UserAgent:  userAgent,
		HostHeader: parsed.Host,
	}
	if trackerCompat != nil {
		announceOpt.HttpRequestDirector = trackerCompat.DirectRequest
	}
	_, err = tc.Announce(ctx, req, announceOpt)
	if err != nil && logger != nil {
		logger.Debug("bt tracker stopped announce failed",
			slog.String("tracker", redact.URL(trackerURL)),
			slog.String("err", redact.Error(err)),
		)
	}
}
