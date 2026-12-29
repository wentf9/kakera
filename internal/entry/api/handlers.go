package api

import (
	"bytes"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func (h *Handler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}

func (h *Handler) handleVersion(w http.ResponseWriter, _ *http.Request) {
	features := []string{
		"rest-v1",
		"sse",
		"hotswap",
		"search",
		"bt-sequential",
		"bt-file-priority",
		"delete-files",
		"recheck",
		"peers",
		"servers",
		"trackers",
		"bitfield",
		"categories",
		"tags",
		"metalink",
		"netrc",
		"hls-live",
		"hls-multitrack",
		"dash",
	}
	if h.enableMetrics.Load() {
		features = append(features, "metrics")
	}
	if h.enablePprof.Load() {
		features = append(features, "pprof")
	}
	if h.runtimeConfigStore != nil {
		features = append(features, "runtime-config", "config-reload")
	}
	if h.httpCookieStore != nil {
		features = append(features, "http-cookies")
	}
	rawProtocols := h.backend.EnabledProtocols()
	protocols := make([]string, 0, len(rawProtocols))
	for _, p := range rawProtocols {
		if p.IsValid() {
			protocols = append(protocols, p.String())
		}
	}
	writeJSON(w, http.StatusOK, VersionResponse{
		Version:   h.buildVersion,
		Protocols: protocols,
		Features:  features,
	})
}

func (h *Handler) handleStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	globalStat, err := h.backend.GlobalStat(ctx)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	counts, err := h.backend.StateCounts(ctx)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatsResponse{
		DownloadSpeed:          counts.DownloadSpeed,
		UploadSpeed:            counts.UploadSpeed,
		EffectiveDownloadLimit: globalStat.EffectiveDownloadLimit,
		EffectiveUploadLimit:   globalStat.EffectiveUploadLimit,
		ActiveConnections:      counts.ActiveConnections,
		NumActive:              globalStat.NumActive,
		NumWaiting:             globalStat.NumWaiting,
		NumStopped:             globalStat.NumStopped,
		NumStoppedTotal:        globalStat.NumStoppedTotal,
		Counts: StateCountsDTO{
			Pending:    counts.Pending,
			Resolving:  counts.Resolving,
			Active:     counts.Active,
			Paused:     counts.Paused,
			Verifying:  counts.Verifying,
			Finalizing: counts.Finalizing,
			Seeding:    counts.Seeding,
			Completed:  counts.Completed,
			Error:      counts.Error,
			Removed:    counts.Removed,
		},
	})
}

func (h *Handler) readBoundedBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	limited := http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
			return nil, fmt.Errorf("%w: request body exceeds maximum size", ErrBadRequest)
		}
		return nil, fmt.Errorf("%w: read request body: %s", ErrBadRequest, redact.Text(err.Error()))
	}
	return body, nil
}

func (h *Handler) readStrictJSONObject(w http.ResponseWriter, r *http.Request, dst any) error {
	if err := requireJSONContentType(r); err != nil {
		return err
	}
	if r.Body == nil {
		return fmt.Errorf("%w: invalid JSON request body", ErrBadRequest)
	}
	body, err := h.readBoundedBody(w, r)
	if err != nil {
		return err
	}
	return decodeStrictJSONObject(body, dst)
}

func (h *Handler) readOptionalStrictJSONObject(w http.ResponseWriter, r *http.Request, dst any) error {
	if err := validateOptionalJSONContentType(r); err != nil {
		return err
	}
	if r.Body == nil {
		return nil
	}
	body, err := h.readBoundedBody(w, r)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := requireJSONContentType(r); err != nil {
		return err
	}
	return decodeStrictJSONObject(body, dst)
}

func decodeStrictJSONObject(body []byte, dst any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("%w: invalid JSON request body", ErrBadRequest)
	}
	if err := jsonv2.Unmarshal(trimmed, dst, jsonv2.RejectUnknownMembers(true)); err != nil {
		return classifyJSONDecodeError(err)
	}
	return nil
}

func classifyJSONDecodeError(err error) error {
	switch {
	case errors.Is(err, option.ErrInvalidChecksum):
		return fmt.Errorf("%w: invalid checksum", engine.ErrInvalidChecksum)
	case errors.Is(err, option.ErrInvalidOption),
		errors.Is(err, option.ErrInvalidByteRate),
		errors.Is(err, option.ErrInvalidByteSize),
		errors.Is(err, option.ErrInvalidFileSelection),
		errors.Is(err, option.ErrInvalidSeedTime),
		errors.Is(err, option.ErrInvalidProxyOverride),
		errors.Is(err, algebraic.ErrInvalidDuration):
		return fmt.Errorf("%w: invalid option value", engine.ErrInvalidOption)
	default:
		return fmt.Errorf("%w: invalid JSON request body", ErrBadRequest)
	}
}

func (h *Handler) decodeTorrentBase64(raw string) ([]byte, error) {
	return h.decodeBase64Payload(raw, "torrent_base64")
}

// decodeBase64Payload 解码并校验受 maxBodyBytes 限制的 base64 请求载荷。
func (h *Handler) decodeBase64Payload(raw, fieldName string) ([]byte, error) {
	cleaned := strings.NewReplacer("\r", "", "\n", "").Replace(strings.TrimSpace(raw))
	if cleaned == "" {
		return nil, fmt.Errorf("%w: %s must not be empty", ErrBadRequest, fieldName)
	}
	if h.maxBodyBytes > 0 && int64(base64.StdEncoding.DecodedLen(len(cleaned)))-2 > h.maxBodyBytes {
		return nil, fmt.Errorf("%w: %s payload exceeds maximum size", ErrBadRequest, fieldName)
	}
	metaBlob, err := base64.StdEncoding.DecodeString(cleaned)
	if err != nil || len(metaBlob) == 0 {
		return nil, fmt.Errorf("%w: %s must be valid base64", ErrBadRequest, fieldName)
	}
	if h.maxBodyBytes > 0 && int64(len(metaBlob)) > h.maxBodyBytes {
		return nil, fmt.Errorf("%w: %s payload exceeds maximum size", ErrBadRequest, fieldName)
	}
	return metaBlob, nil
}

func decodeOptionalPosition(pos *int) (algebraic.Option[int], error) {
	if pos == nil {
		return algebraic.None[int](), nil
	}
	if *pos < 0 {
		return algebraic.None[int](), fmt.Errorf("%w: position must be non-negative", engine.ErrInvalidOption)
	}
	return algebraic.Some(*pos), nil
}

func parsePathTaskID(r *http.Request) (task.TaskID, error) {
	raw := r.PathValue("id")
	id, err := task.ParseTaskID(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", engine.ErrInvalidTaskID, err)
	}
	return id, nil
}

func parseBoolQueryParam(r *http.Request, name string) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%w: query parameter %s must be boolean", ErrBadRequest, name)
	}
	return b, nil
}

func parseTaskFilterQuery(r *http.Request) (engine.TaskFilter, error) {
	q := r.URL.Query()
	filter := engine.TaskFilter{
		Query: q.Get("q"),
	}
	states, err := parseStateQueryParams(q["state"])
	if err != nil {
		return engine.TaskFilter{}, err
	}
	filter.States = states

	protocols, err := parseProtocolQueryParams(q["protocol"])
	if err != nil {
		return engine.TaskFilter{}, err
	}
	filter.Protocols = protocols
	if err := applyTaxonomyFilterQuery(r, &filter); err != nil {
		return engine.TaskFilter{}, err
	}

	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		n, convErr := strconv.Atoi(rawOffset)
		if convErr != nil || n < 0 {
			return engine.TaskFilter{}, fmt.Errorf("%w: offset must be a non-negative integer", engine.ErrInvalidOption)
		}
		filter.Offset = n
	}
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, convErr := strconv.Atoi(rawLimit)
		if convErr != nil || n < 0 {
			return engine.TaskFilter{}, fmt.Errorf("%w: limit must be a non-negative integer", engine.ErrInvalidOption)
		}
		filter.Limit = n
	}
	return filter, nil
}

func parseStateQueryParams(values []string) ([]task.TaskStateKind, error) {
	var out []task.TaskStateKind
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			trimmed := strings.ToLower(strings.TrimSpace(part))
			if trimmed == "" {
				continue
			}
			st, err := task.ParseTaskStateKind(trimmed)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid state %q", engine.ErrInvalidOption, redact.Text(trimmed))
			}
			out = append(out, st)
		}
	}
	return out, nil
}

func parseProtocolQueryParams(values []string) ([]task.Protocol, error) {
	var out []task.Protocol
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			trimmed := strings.ToLower(strings.TrimSpace(part))
			if trimmed == "" {
				continue
			}
			proto, err := task.ParseProtocol(trimmed)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid protocol %q", engine.ErrInvalidOption, redact.Text(trimmed))
			}
			out = append(out, proto)
		}
	}
	return out, nil
}
