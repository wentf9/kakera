package api

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/wentf9/kakera/core/events"
)

type sseDroppedDTO struct {
	Dropped uint64 `json:"dropped"`
}

type sseEventEnvelopeDTO struct {
	Seq       uint64            `json:"seq"`
	At        string            `json:"at"`
	Type      string            `json:"type"`
	TaskID    string            `json:"task_id,omitempty"`
	Protocol  string            `json:"protocol,omitempty"`
	From      string            `json:"from,omitempty"`
	To        string            `json:"to,omitempty"`
	ErrorKind string            `json:"error_kind,omitempty"`
	Message   string            `json:"message,omitempty"`
	Keys      []string          `json:"keys,omitempty"`
	Progress  *sseProgressDTO   `json:"progress,omitempty"`
	Metrics   *sseMetricsDTO    `json:"metrics,omitempty"`
	Stat      *sseGlobalStatDTO `json:"stat,omitempty"`
}

type sseProgressDTO struct {
	TotalLength     int64 `json:"total_length"`
	CompletedLength int64 `json:"completed_length"`
	UploadedLength  int64 `json:"uploaded_length"`
}

type sseMetricsDTO struct {
	DownloadSpeed int64 `json:"download_speed"`
	UploadSpeed   int64 `json:"upload_speed"`
	Connections   int   `json:"connections"`
	NumSeeders    int   `json:"num_seeders"`
}

type sseGlobalStatDTO struct {
	DownloadSpeed          int64 `json:"download_speed"`
	UploadSpeed            int64 `json:"upload_speed"`
	EffectiveDownloadLimit int64 `json:"effective_download_limit"`
	EffectiveUploadLimit   int64 `json:"effective_upload_limit"`
	NumActive              int   `json:"num_active"`
	NumWaiting             int   `json:"num_waiting"`
	NumStopped             int   `json:"num_stopped"`
	NumStoppedTotal        int   `json:"num_stopped_total"`
}

func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	if !h.acquireSSESlot() {
		writeEngineError(w, ErrHandlerClosed)
		return
	}
	defer h.releaseSSESlot()

	streamCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stopShutdownBridge := context.AfterFunc(h.shutdownCtx, cancel)
	defer stopShutdownBridge()

	sub, err := h.backend.SubscribeEvents(streamCtx)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if sub == nil {
		writeEngineError(w, ErrHandlerClosed)
		return
	}
	defer sub.Close()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	if err := h.writeAndFlushSSE(w, rc, []byte(": connected\n\n")); err != nil {
		return
	}

	h.streamSSELoop(streamCtx, w, rc, sub)
}

func (h *Handler) streamSSELoop(
	streamCtx context.Context,
	w http.ResponseWriter,
	rc *http.ResponseController,
	sub *events.SystemSubscription,
) {
	for {
		cont, err := h.streamSSEStep(streamCtx, w, rc, sub)
		if err != nil || !cont {
			return
		}
	}
}

func (h *Handler) streamSSEStep(
	streamCtx context.Context,
	w http.ResponseWriter,
	rc *http.ResponseController,
	sub *events.SystemSubscription,
) (bool, error) {
	if err := h.flushSSEDroppedDelta(w, rc, sub); err != nil {
		return false, err
	}

	waitCtx, waitCancel := context.WithTimeout(streamCtx, h.sseKeepalive)
	ev, ok, err := sub.Next(waitCtx)
	waitCancel()

	if err != nil {
		if streamCtx.Err() != nil {
			return false, streamCtx.Err()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		if wErr := h.writeAndFlushSSE(w, rc, []byte(": keepalive\n\n")); wErr != nil {
			return false, wErr
		}
		return true, nil
	}
	if !ok {
		return false, nil
	}
	if err := h.flushSSEDroppedDelta(w, rc, sub); err != nil {
		return false, err
	}
	if err := h.writeSSEEvent(w, rc, ev); err != nil {
		return false, err
	}
	return true, nil
}

func (h *Handler) flushSSEDroppedDelta(w http.ResponseWriter, rc *http.ResponseController, sub *events.SystemSubscription) error {
	if dropped := sub.DrainDroppedDelta(); dropped > 0 {
		return h.writeSSEDropped(w, rc, dropped)
	}
	return nil
}

func (h *Handler) writeAndFlushSSE(w http.ResponseWriter, rc *http.ResponseController, payload []byte) error {
	if h.sseWriteTimeout > 0 {
		_ = rc.SetWriteDeadline(time.Now().Add(h.sseWriteTimeout))
		defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	}
	if _, err := w.Write(payload); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

func (h *Handler) acquireSSESlot() bool {
	h.sseMu.Lock()
	defer h.sseMu.Unlock()
	if h.closed {
		return false
	}
	h.activeSSE++
	return true
}

func (h *Handler) releaseSSESlot() {
	h.sseMu.Lock()
	h.activeSSE--
	if h.closed && h.activeSSE == 0 && h.sseDrainedCh != nil {
		close(h.sseDrainedCh)
		h.sseDrainedCh = nil
	}
	h.sseMu.Unlock()
}

func (h *Handler) writeSSEDropped(w http.ResponseWriter, rc *http.ResponseController, dropped uint64) error {
	raw, err := jsonv2.Marshal(sseDroppedDTO{Dropped: dropped})
	if err != nil {
		return err
	}
	payload := fmt.Appendf(nil, "event: dropped\ndata: %s\n\n", raw)
	return h.writeAndFlushSSE(w, rc, payload)
}

func (h *Handler) writeSSEEvent(w http.ResponseWriter, rc *http.ResponseController, ev events.Event) error {
	env, ok := buildSSEEnvelope(ev)
	if !ok {
		return nil
	}
	raw, err := jsonv2.Marshal(env)
	if err != nil {
		return err
	}
	payload := fmt.Appendf(nil, "id: %d\nevent: %s\ndata: %s\n\n", env.Seq, env.Type, raw)
	return h.writeAndFlushSSE(w, rc, payload)
}

func buildSSEEnvelope(ev events.Event) (sseEventEnvelopeDTO, bool) {
	if ev == nil || !ev.IsValid() {
		return sseEventEnvelopeDTO{}, false
	}
	meta := ev.Meta()
	env := sseEventEnvelopeDTO{
		Seq:  meta.Seq(),
		At:   formatTimestamp(meta.At()),
		Type: ev.Kind().String(),
	}
	if id := ev.TaskID(); id.IsValid() {
		env.TaskID = id.String()
	}

	switch e := ev.(type) {
	case *events.TaskAdded:
		env.Protocol = e.Protocol().String()
		return env, true
	case *events.TaskStateChanged:
		env.From = e.From().String()
		env.To = e.To().String()
		if p := e.Protocol(); p.IsValid() {
			env.Protocol = p.String()
		}
		return env, true
	case *events.TaskProgressUpdated:
		p := e.Progress()
		env.Progress = &sseProgressDTO{
			TotalLength:     p.TotalLength,
			CompletedLength: p.CompletedLength,
			UploadedLength:  p.UploadedLength,
		}
		env.Metrics = &sseMetricsDTO{
			DownloadSpeed: p.DownloadSpeed,
			UploadSpeed:   p.UploadSpeed,
			Connections:   p.Connections,
			NumSeeders:    p.NumSeeders,
		}
		return env, true
	case *events.TaskCompleted:
		return env, true
	case *events.TaskErrored:
		env.ErrorKind = e.ErrorKind().String()
		env.Message = e.Message()
		return env, true
	case *events.TaskRemoved:
		return env, true
	case *events.GlobalConfigChanged:
		env.Keys = e.Keys()
		return env, true
	case *events.GlobalStatUpdated:
		st := e.Stat()
		env.Stat = &sseGlobalStatDTO{
			DownloadSpeed:          st.DownloadSpeed,
			UploadSpeed:            st.UploadSpeed,
			EffectiveDownloadLimit: st.EffectiveDownloadLimit,
			EffectiveUploadLimit:   st.EffectiveUploadLimit,
			NumActive:              st.NumActive,
			NumWaiting:             st.NumWaiting,
			NumStopped:             st.NumStopped,
			NumStoppedTotal:        st.NumStoppedTotal,
		}
		return env, true
	default:
		return sseEventEnvelopeDTO{}, false
	}
}
