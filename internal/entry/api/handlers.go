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
		"rest-v2",
		"sse",
		"hotswap",
		"search",
		"bt-sequential",
		"bt-file-priority",
		"proxy-rules",
		"delete-files",
		"recheck",
		"peers",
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
		DownloadSpeed:     counts.DownloadSpeed,
		UploadSpeed:       counts.UploadSpeed,
		ActiveConnections: counts.ActiveConnections,
		NumActive:         globalStat.NumActive,
		NumWaiting:        globalStat.NumWaiting,
		NumStopped:        globalStat.NumStopped,
		NumStoppedTotal:   globalStat.NumStoppedTotal,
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

func (h *Handler) handleListTasks(w http.ResponseWriter, r *http.Request) {
	filter, err := parseTaskFilterQuery(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	res, err := h.backend.SearchTasks(r.Context(), filter)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	items := make([]TaskDTO, len(res.Items))
	for i, t := range res.Items {
		items[i] = mapTaskToDTO(t)
	}
	writeJSON(w, http.StatusOK, TaskListResponse{
		Total: res.Total,
		Items: items,
	})
}

func (h *Handler) handleAddTask(w http.ResponseWriter, r *http.Request) {
	var req AddTaskRequest
	if err := h.readJSONBody(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if len(req.URIs) == 0 {
		writeEngineError(w, fmt.Errorf("%w: uris must not be empty", engine.ErrInvalidURI))
		return
	}
	layer, err := buildAddTaskOptionLayer(&req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	posOpt, err := decodeOptionalPosition(req.Position)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	catOpt, tags, err := parseOptionalCategoryAndTags(req.Category, req.Tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	t, err := h.backend.AddURI(r.Context(), engine.AddURIRequest{
		URIs:     req.URIs,
		Options:  layer,
		Category: catOpt,
		Tags:     tags,
		Position: posOpt,
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, mapTaskToDTO(t))
}

func (h *Handler) handleAddTorrent(w http.ResponseWriter, r *http.Request) {
	var req AddTorrentRequest
	if err := h.readJSONBody(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	metaBlob, err := h.decodeTorrentBase64(req.TorrentBase64)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	layer, err := buildAddTorrentOptionLayer(&req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	posOpt, err := decodeOptionalPosition(req.Position)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	catOpt, tags, err := parseOptionalCategoryAndTags(req.Category, req.Tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	t, err := h.backend.AddTorrent(r.Context(), engine.AddTorrentRequest{
		MetaBlob: metaBlob,
		URIs:     req.URIs,
		Options:  layer,
		Category: catOpt,
		Tags:     tags,
		Position: posOpt,
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, mapTaskToDTO(t))
}

func (h *Handler) handleGetTask(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	t, err := h.backend.GetTask(r.Context(), gid)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(t))
}

func (h *Handler) handleGetTaskOptions(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	eff, err := h.backend.GetTaskOption(r.Context(), gid)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapEffectiveTaskOptionsToMap(eff))
}

func (h *Handler) handlePatchTaskOptions(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var raw map[string]any
	if err := h.readJSONBody(w, r, &raw); err != nil {
		writeEngineError(w, err)
		return
	}
	if raw == nil {
		writeEngineError(w, fmt.Errorf("%w: options object is required", ErrBadRequest))
		return
	}
	layer, err := decodeOptionLayerMap(raw, true)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.ChangeTaskOption(r.Context(), gid, layer); err != nil {
		writeEngineError(w, err)
		return
	}
	eff, err := h.backend.GetTaskOption(r.Context(), gid)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapEffectiveTaskOptionsToMap(eff))
}

func (h *Handler) handleHotSwapTask(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req HotSwapRequest
	if err := h.readJSONBody(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if len(req.URIs) == 0 && req.Headers == nil {
		writeEngineError(w, fmt.Errorf("%w: uris or headers must be provided", ErrBadRequest))
		return
	}
	if req.Headers != nil {
		hdrLayer := option.TaskOptionLayer{
			Header: algebraic.Some(*req.Headers),
		}
		if err := hdrLayer.ValidateTaskScope(); err != nil {
			writeEngineError(w, wrapOptionErr(err))
			return
		}
		if err := h.backend.ChangeTaskOption(r.Context(), gid, hdrLayer); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	if len(req.URIs) > 0 {
		if err := h.backend.UpdateURIs(r.Context(), gid, req.URIs); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	t, err := h.backend.GetTask(r.Context(), gid)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(t))
}

func (h *Handler) handlePauseTask(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	force, err := parseBoolQueryParam(r, "force")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if force {
		err = h.backend.ForcePause(r.Context(), gid)
	} else {
		err = h.backend.Pause(r.Context(), gid)
	}
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}

func (h *Handler) handleResumeTask(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.Unpause(r.Context(), gid); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}

func (h *Handler) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	force, err := parseBoolQueryParam(r, "force")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	purge, err := parseBoolQueryParam(r, "purge")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	deleteFiles, err := parseBoolQueryParam(r, "delete_files")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	res, err := h.backend.RemoveWithOptions(r.Context(), gid, engine.RemoveOptions{
		Force:       force,
		Purge:       purge,
		DeleteFiles: deleteFiles,
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var warnings []string
	if len(res.Warnings) > 0 {
		warnings = make([]string, len(res.Warnings))
		for i, warning := range res.Warnings {
			warnings[i] = redact.Text(warning)
		}
	}
	writeJSON(w, http.StatusOK, DeleteTaskResponse{
		Status:       "ok",
		DeletedFiles: res.DeletedFiles,
		Warnings:     warnings,
	})
}

func (h *Handler) handleGetGlobalOptions(w http.ResponseWriter, r *http.Request) {
	snap, err := h.backend.GetEffectiveGlobalOptions(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapGlobalOptionsToMap(snap))
}

func (h *Handler) handlePatchGlobalOptions(w http.ResponseWriter, r *http.Request) {
	var raw map[string]any
	if err := h.readJSONBody(w, r, &raw); err != nil {
		writeEngineError(w, err)
		return
	}
	if raw == nil {
		writeEngineError(w, fmt.Errorf("%w: options object is required", ErrBadRequest))
		return
	}
	layer, err := decodeOptionLayerMap(raw, false)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.ChangeGlobalOption(r.Context(), layer); err != nil {
		writeEngineError(w, err)
		return
	}
	snap, err := h.backend.GetEffectiveGlobalOptions(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapGlobalOptionsToMap(snap))
}

func (h *Handler) handleGetProxyRules(w http.ResponseWriter, _ *http.Request) {
	if h.proxyRuleStore == nil {
		writeEngineError(w, fmt.Errorf("%w: proxy rule store is not configured", ErrNotConfigured))
		return
	}
	writeJSON(w, http.StatusOK, ProxyRulesResponse{
		Rules: redactProxyRuleDTOs(h.proxyRuleStore.ListRules()),
	})
}

func (h *Handler) handlePutProxyRules(w http.ResponseWriter, r *http.Request) {
	if h.proxyRuleStore == nil {
		writeEngineError(w, fmt.Errorf("%w: proxy rule store is not configured", ErrNotConfigured))
		return
	}
	body, err := h.readBoundedBody(w, r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	rules, err := decodeProxyRulesBody(body)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validateProxyRuleDTOs(rules); err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.proxyRuleStore.ReplaceRules(r.Context(), rules); err != nil {
		writeProxyStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ProxyRulesResponse{
		Rules: redactProxyRuleDTOs(h.proxyRuleStore.ListRules()),
	})
}

func (h *Handler) readBoundedBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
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

func (h *Handler) readJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	body, err := h.readBoundedBody(w, r)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return fmt.Errorf("%w: empty request body", ErrBadRequest)
	}
	if err := jsonv2.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("%w: malformed JSON body: %s", ErrBadRequest, redact.Text(err.Error()))
	}
	return nil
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

func buildAddTaskOptionLayer(req *AddTaskRequest) (option.TaskOptionLayer, error) {
	var layer option.TaskOptionLayer
	if len(req.Options) > 0 {
		var err error
		layer, err = decodeOptionLayerMap(req.Options, true)
		if err != nil {
			return option.TaskOptionLayer{}, err
		}
	}
	if err := overlayAddTaskFields(&layer, req); err != nil {
		return option.TaskOptionLayer{}, err
	}
	if err := layer.ValidateTaskScope(); err != nil {
		return option.TaskOptionLayer{}, wrapOptionErr(err)
	}
	return layer, nil
}

func overlayAddTaskFields(layer *option.TaskOptionLayer, req *AddTaskRequest) error {
	if req.Dir != nil {
		layer.Dir = algebraic.Some(*req.Dir)
	}
	if req.Out != nil {
		layer.Out = algebraic.Some(*req.Out)
	}
	if req.Headers != nil {
		layer.Header = algebraic.Some(*req.Headers)
	}
	if req.Split != nil {
		layer.Split = algebraic.Some(*req.Split)
	}
	if br, ok, err := decodeByteRateJSONValue("max_download_limit", req.MaxDownloadLimit); err != nil {
		return err
	} else if ok {
		layer.MaxDownloadLimit = algebraic.Some(br)
	}
	if br, ok, err := decodeByteRateJSONValue("max_upload_limit", req.MaxUploadLimit); err != nil {
		return err
	} else if ok {
		layer.MaxUploadLimit = algebraic.Some(br)
	}
	if req.AllProxy != nil {
		layer.AllProxy = algebraic.Some(*req.AllProxy)
	}
	if req.CheckCertificate != nil {
		layer.CheckCertificate = algebraic.Some(*req.CheckCertificate)
	}
	if req.BTSequential != nil {
		layer.SequentialDownload = algebraic.Some(*req.BTSequential)
	}
	if req.Checksum != nil {
		cs, err := option.ParseChecksum(*req.Checksum)
		if err != nil {
			return fmt.Errorf("%w: %w", engine.ErrInvalidChecksum, err)
		}
		layer.Checksum = algebraic.Some(cs)
	}
	if req.SelectFile != nil {
		sel, err := option.ParseFileSelection(*req.SelectFile)
		if err != nil {
			return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
		}
		layer.SelectFile = algebraic.Some(sel)
	}
	return nil
}

func buildAddTorrentOptionLayer(req *AddTorrentRequest) (option.TaskOptionLayer, error) {
	var layer option.TaskOptionLayer
	if len(req.Options) > 0 {
		var err error
		layer, err = decodeOptionLayerMap(req.Options, true)
		if err != nil {
			return option.TaskOptionLayer{}, err
		}
	}
	if req.Dir != nil {
		layer.Dir = algebraic.Some(*req.Dir)
	}
	if br, ok, err := decodeByteRateJSONValue("max_upload_limit", req.MaxUploadLimit); err != nil {
		return option.TaskOptionLayer{}, err
	} else if ok {
		layer.MaxUploadLimit = algebraic.Some(br)
	}
	if req.BTSequential != nil {
		layer.SequentialDownload = algebraic.Some(*req.BTSequential)
	}
	if req.SelectFile != nil {
		sel, err := option.ParseFileSelection(*req.SelectFile)
		if err != nil {
			return option.TaskOptionLayer{}, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
		}
		layer.SelectFile = algebraic.Some(sel)
	}
	if err := layer.ValidateTaskScope(); err != nil {
		return option.TaskOptionLayer{}, wrapOptionErr(err)
	}
	return layer, nil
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

func parsePathGID(r *http.Request) (task.GID, error) {
	var zero task.GID
	raw := r.PathValue("gid")
	gid, err := task.ParseGID(raw)
	if err != nil {
		return zero, fmt.Errorf("%w: %w", engine.ErrInvalidGID, err)
	}
	return gid, nil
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

func decodeProxyRulesBody(body []byte) ([]ProxyRuleDTO, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: empty proxy rules body", ErrBadRequest)
	}
	if trimmed[0] == '[' {
		var rules []ProxyRuleDTO
		if err := jsonv2.Unmarshal(trimmed, &rules); err != nil {
			return nil, fmt.Errorf("%w: malformed proxy rules JSON: %s", ErrBadRequest, redact.Text(err.Error()))
		}
		return rules, nil
	}
	var payload struct {
		Rules *[]ProxyRuleDTO `json:"rules"`
	}
	if err := jsonv2.Unmarshal(trimmed, &payload); err != nil {
		return nil, fmt.Errorf("%w: malformed proxy rules JSON: %s", ErrBadRequest, redact.Text(err.Error()))
	}
	if payload.Rules == nil {
		return nil, fmt.Errorf("%w: rules array is required", ErrBadRequest)
	}
	return *payload.Rules, nil
}

func validateProxyRuleDTOs(rules []ProxyRuleDTO) error {
	for i, r := range rules {
		if strings.ContainsAny(r.Kind+r.Pattern+r.Action+r.ProxyURL, "\x00\r\n") {
			return fmt.Errorf("%w: rules[%d] contains control characters", ErrBadRequest, i)
		}
		kind := strings.ToLower(strings.TrimSpace(r.Kind))
		switch kind {
		case "domain_suffix", "domain-suffix", "keyword", "cidr":
			if strings.TrimSpace(r.Pattern) == "" {
				return fmt.Errorf("%w: rules[%d].pattern is required for %s", ErrBadRequest, i, kind)
			}
		case "default":
			if strings.TrimSpace(r.Pattern) != "" {
				return fmt.Errorf("%w: rules[%d].pattern must be empty for default rule", ErrBadRequest, i)
			}
		default:
			return fmt.Errorf("%w: rules[%d].kind %q is invalid", ErrBadRequest, i, redact.Text(r.Kind))
		}
		action := strings.ToLower(strings.TrimSpace(r.Action))
		switch action {
		case "direct":
			if strings.TrimSpace(r.ProxyURL) != "" {
				return fmt.Errorf("%w: rules[%d].proxy_url must be empty when action is direct", ErrBadRequest, i)
			}
		case "proxy":
			if strings.TrimSpace(r.ProxyURL) == "" {
				return fmt.Errorf("%w: rules[%d].proxy_url is required when action is proxy", ErrBadRequest, i)
			}
		default:
			return fmt.Errorf("%w: rules[%d].action %q must be direct or proxy", ErrBadRequest, i, redact.Text(r.Action))
		}
	}
	return nil
}

func redactProxyRuleDTOs(in []ProxyRuleDTO) []ProxyRuleDTO {
	out := make([]ProxyRuleDTO, len(in))
	for i, r := range in {
		out[i] = ProxyRuleDTO{
			Kind:     r.Kind,
			Pattern:  r.Pattern,
			Action:   r.Action,
			ProxyURL: redact.ProxyURL(r.ProxyURL),
		}
	}
	return out
}

func writeProxyStoreError(w http.ResponseWriter, err error) {
	writeEngineError(w, err)
}
