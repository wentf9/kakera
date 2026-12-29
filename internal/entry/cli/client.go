package cli

import (
	"bufio"
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

const (
	mib                 = 1 << 20
	maxAPIResponseBytes = 16 * mib
	maxSSELineBytes     = 1 * mib
	maxSSEEventBytes    = 4 * mib
)

type TaskFileDTO struct {
	Index           int    `json:"index"`
	Path            string `json:"path"`
	Length          int64  `json:"length"`
	CompletedLength int64  `json:"completed_length"`
	Selected        bool   `json:"selected"`
	Priority        int    `json:"priority"`
}

type TaskProgressDTO struct {
	TotalLength     int64            `json:"total_length"`
	CompletedLength int64            `json:"completed_length"`
	UploadedLength  int64            `json:"uploaded_length"`
	Bitfield        string           `json:"bitfield,omitempty"`
	PieceLength     int64            `json:"piece_length,omitzero"`
	NumPieces       int              `json:"num_pieces,omitzero"`
	Segments        []TaskSegmentDTO `json:"segments,omitempty"`
}

type TaskMetricsDTO struct {
	DownloadSpeed  int64 `json:"download_speed"`
	UploadSpeed    int64 `json:"upload_speed"`
	Connections    int   `json:"connections"`
	NumSeeders     int   `json:"num_seeders"`
	VerifiedLength int64 `json:"verified_length,omitzero"`
}

type TaskDTO struct {
	ID           string          `json:"id"`
	Protocol     string          `json:"protocol"`
	State        string          `json:"state"`
	Name         string          `json:"name"`
	Category     string          `json:"category,omitempty"`
	Tags         []string        `json:"tags"`
	URIs         []string        `json:"uris"`
	Dir          string          `json:"dir"`
	InfoHash     string          `json:"info_hash,omitempty"`
	Progress     TaskProgressDTO `json:"progress"`
	Metrics      TaskMetricsDTO  `json:"metrics"`
	ErrorKind    string          `json:"error_kind,omitempty"`
	ErrorMessage string          `json:"error_message,omitempty"`
	CreatedAt    string          `json:"created_at"`
	UpdatedAt    string          `json:"updated_at"`
	CompletedAt  string          `json:"completed_at,omitempty"`
	Files        []TaskFileDTO   `json:"files"`
}

type TaskListDTO struct {
	Total int       `json:"total"`
	Items []TaskDTO `json:"items"`
}

type StatsDTO struct {
	DownloadSpeed          int64          `json:"download_speed"`
	UploadSpeed            int64          `json:"upload_speed"`
	EffectiveDownloadLimit int64          `json:"effective_download_limit"`
	EffectiveUploadLimit   int64          `json:"effective_upload_limit"`
	ActiveConnections      int            `json:"active_connections"`
	NumActive              int            `json:"num_active"`
	NumWaiting             int            `json:"num_waiting"`
	NumStopped             int            `json:"num_stopped"`
	NumStoppedTotal        int            `json:"num_stopped_total"`
	Counts                 map[string]int `json:"counts"`
}

type TaskOptionsResponse struct {
	Effective EffectiveTaskOptionsViewDTO `json:"effective"`
	Overrides TaskOptionsViewDTO          `json:"overrides"`
}

type AddTaskRequest struct {
	URIs     []string            `json:"uris"`
	Category string              `json:"category,omitempty"`
	Tags     []string            `json:"tags,omitempty"`
	Position *int                `json:"position,omitzero"`
	Paused   bool                `json:"paused,omitzero"`
	Options  *option.TaskOptions `json:"options,omitzero"`
}

type HotSwapRequest struct {
	URIs   []string  `json:"uris"`
	Header *[]string `json:"header,omitzero"`
}

type ListTasksFilter struct {
	Query         string
	State         string
	Protocol      string
	Category      string
	Uncategorized bool
	Tags          []string
	Untagged      bool
	Offset        int
	Limit         int
}

type StatusResponse struct {
	Status string `json:"status"`
}

type DeleteTaskOptions struct {
	Force       bool
	Purge       bool
	DeleteFiles bool
}

type DeleteTaskResponse struct {
	Status       string   `json:"status"`
	DeletedFiles []string `json:"deleted_files,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
}

type SSEEvent struct {
	Event string
	Data  string
	ID    string
}

type apiErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e == nil {
		return ErrAPIStatus.Error()
	}
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("HTTP %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Message != "" {
		return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
	}
	if e.Code != "" {
		return fmt.Sprintf("HTTP %d (%s)", e.StatusCode, e.Code)
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

func (e *APIError) Unwrap() error {
	return ErrAPIStatus
}

type APIClientConfig struct {
	BaseURL    string
	Token      string
	Timeout    time.Duration
	HTTPClient *http.Client
}

//kakera:opaque
//kakera:failclosed
type APIClient struct {
	valid      bool
	baseURL    string
	token      string
	timeout    time.Duration
	httpClient *http.Client
}

func rejectAPIRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func NewAPIClient(cfg APIClientConfig) (*APIClient, error) {
	rawURL := strings.TrimSpace(cfg.BaseURL)
	if rawURL == "" {
		rawURL = DefaultAPIURL
	}
	baseURL, err := normalizeAPIURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidAPIConfig, redact.Error(err))
	}
	if strings.ContainsAny(cfg.Token, "\x00\r\n") {
		return nil, fmt.Errorf("%w: token must not contain control characters", ErrInvalidAPIConfig)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultAPITimeout
	}
	var hc *http.Client
	if cfg.HTTPClient == nil {
		var transport http.RoundTripper
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			transport = dt.Clone()
		}
		hc = &http.Client{
			Transport:     transport,
			CheckRedirect: rejectAPIRedirect,
		}
	} else {
		cloned := *cfg.HTTPClient
		cloned.CheckRedirect = rejectAPIRedirect
		hc = &cloned
	}
	return &APIClient{
		valid:      true,
		baseURL:    baseURL,
		token:      cfg.Token,
		timeout:    timeout,
		httpClient: hc,
	}, nil
}

func (c *APIClient) IsValid() bool {
	return c != nil && c.valid && c.httpClient != nil
}

func (c *APIClient) RedactedBaseURL() string {
	if !c.IsValid() {
		return ""
	}
	return redact.URL(c.baseURL)
}

func (c *APIClient) Close() {
	if !c.IsValid() {
		return
	}
	c.httpClient.CloseIdleConnections()
}

func (c *APIClient) GetStats(ctx context.Context) (StatsDTO, error) {
	var out StatsDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/stats", nil, nil, &out); err != nil {
		return StatsDTO{}, err
	}
	return out, nil
}

func (c *APIClient) ListTasks(ctx context.Context, filter ListTasksFilter) (TaskListDTO, error) {
	if !c.IsValid() {
		return TaskListDTO{}, ErrInvalidAPIConfig
	}
	q := url.Values{}
	if filter.Query != "" {
		q.Set("q", filter.Query)
	}
	if filter.State != "" {
		q.Set("state", filter.State)
	}
	if filter.Protocol != "" {
		q.Set("protocol", filter.Protocol)
	}
	if err := encodeTaxonomyListQuery(q, filter); err != nil {
		return TaskListDTO{}, err
	}
	if filter.Offset > 0 {
		q.Set("offset", strconv.Itoa(filter.Offset))
	}
	if filter.Limit > 0 {
		q.Set("limit", strconv.Itoa(filter.Limit))
	}
	var out TaskListDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/tasks", q, nil, &out); err != nil {
		return TaskListDTO{}, err
	}
	return out, nil
}

func encodeTaxonomyListQuery(q url.Values, filter ListTasksFilter) error {
	if filter.Category != "" && filter.Uncategorized {
		return fmt.Errorf("%w: category and uncategorized filters are mutually exclusive", ErrInvalidArgs)
	}
	if len(filter.Tags) > 0 && filter.Untagged {
		return fmt.Errorf("%w: tags and untagged filters are mutually exclusive", ErrInvalidArgs)
	}
	if filter.Category != "" {
		cat, err := task.ParseCategoryName(filter.Category)
		if err != nil {
			return fmt.Errorf("%w: invalid category %q: %w", ErrInvalidArgs, redactFlagError(filter.Category), err)
		}
		q.Set("category", cat.String())
	} else if filter.Uncategorized {
		q.Set("uncategorized", "true")
	}
	if len(filter.Tags) > 0 {
		normTags, err := parseCLITagList(filter.Tags)
		if err != nil {
			return err
		}
		for _, tg := range normTags {
			q.Add("tag", tg)
		}
	} else if filter.Untagged {
		q.Set("untagged", "true")
	}
	return nil
}

func (c *APIClient) AddTask(ctx context.Context, req AddTaskRequest) (TaskDTO, error) {
	if len(req.URIs) == 0 {
		return TaskDTO{}, fmt.Errorf("%w: at least one URI is required", ErrInvalidArgs)
	}
	var out TaskDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/tasks", nil, req, &out); err != nil {
		return TaskDTO{}, err
	}
	return out, nil
}

func (c *APIClient) GetTask(ctx context.Context, id string) (TaskDTO, error) {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return TaskDTO{}, err
	}
	var out TaskDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/tasks/"+cleanID, nil, nil, &out); err != nil {
		return TaskDTO{}, err
	}
	return out, nil
}

func (c *APIClient) GetTaskOptions(ctx context.Context, id string) (TaskOptionsResponse, error) {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return TaskOptionsResponse{}, err
	}
	var out TaskOptionsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/tasks/"+cleanID+"/options", nil, nil, &out); err != nil {
		return TaskOptionsResponse{}, err
	}
	return out, nil
}

func (c *APIClient) PatchTaskOptions(ctx context.Context, id string, patch option.TaskOptionsPatch) (TaskOptionsResponse, error) {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return TaskOptionsResponse{}, err
	}
	if patch.IsEmpty() {
		return TaskOptionsResponse{}, fmt.Errorf("%w: task options patch must not be empty", ErrInvalidArgs)
	}
	var out TaskOptionsResponse
	if err := c.doJSON(ctx, http.MethodPatch, "/kakera/api/v1/tasks/"+cleanID+"/options", nil, patch, &out); err != nil {
		return TaskOptionsResponse{}, err
	}
	return out, nil
}

func (c *APIClient) PauseTask(ctx context.Context, id string, force bool) error {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return err
	}
	var q url.Values
	if force {
		q = url.Values{"force": []string{"true"}}
	}
	var ack StatusResponse
	return c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/tasks/"+cleanID+"/pause", q, nil, &ack)
}

func (c *APIClient) ResumeTask(ctx context.Context, id string) error {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return err
	}
	var ack StatusResponse
	return c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/tasks/"+cleanID+"/resume", nil, nil, &ack)
}

func (c *APIClient) RecheckTask(ctx context.Context, id string) error {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return err
	}
	var ack StatusResponse
	return c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/tasks/"+cleanID+"/recheck", nil, nil, &ack)
}

func (c *APIClient) HotSwapTask(ctx context.Context, id string, req HotSwapRequest) (TaskDTO, error) {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return TaskDTO{}, err
	}
	if len(req.URIs) == 0 {
		return TaskDTO{}, fmt.Errorf("%w: at least one URI is required", ErrInvalidArgs)
	}
	var out TaskDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/tasks/"+cleanID+"/hotswap", nil, req, &out); err != nil {
		return TaskDTO{}, err
	}
	return out, nil
}

func (c *APIClient) DeleteTask(ctx context.Context, id string, force, purge bool) error {
	_, err := c.DeleteTaskWithOptions(ctx, id, DeleteTaskOptions{Force: force, Purge: purge})
	return err
}

func (c *APIClient) DeleteTaskWithOptions(ctx context.Context, id string, opts DeleteTaskOptions) (DeleteTaskResponse, error) {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return DeleteTaskResponse{}, err
	}
	q := url.Values{}
	if opts.Force {
		q.Set("force", "true")
	}
	if opts.Purge {
		q.Set("purge", "true")
	}
	if opts.DeleteFiles {
		q.Set("delete_files", "true")
	}
	var out DeleteTaskResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/kakera/api/v1/tasks/"+cleanID, q, nil, &out); err != nil {
		return DeleteTaskResponse{}, err
	}
	for i, w := range out.Warnings {
		out.Warnings[i] = c.redactString(w)
	}
	return out, nil
}

func (c *APIClient) StreamEvents(ctx context.Context, onEvent func(SSEEvent) error) error {
	if !c.IsValid() {
		return ErrInvalidAPIConfig
	}
	if onEvent == nil {
		return fmt.Errorf("%w: onEvent callback must not be nil", ErrInvalidArgs)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := c.newRequest(ctx, http.MethodGet, "/kakera/api/v1/events", nil, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %s", ErrAPIRequest, c.redactString(err.Error()))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes))
		return c.parseAPIError(resp.StatusCode, body)
	}
	return readSSEStream(ctx, resp.Body, onEvent, c.redactString)
}

func (c *APIClient) doJSON(
	ctx context.Context,
	method, path string,
	query url.Values,
	reqPayload any,
	respTarget any,
) error {
	if !c.IsValid() {
		return ErrInvalidAPIConfig
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var bodyReader io.Reader
	if reqPayload != nil {
		encoded, err := jsonv2.Marshal(reqPayload)
		if err != nil {
			return fmt.Errorf("%w: encode request: %s", ErrAPIRequest, c.redactString(err.Error()))
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := c.newRequest(reqCtx, method, path, query, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if reqPayload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrAPIRequest, c.redactString(err.Error()))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if readErr != nil {
		return fmt.Errorf("%w: read response: %s", ErrAPIRequest, c.redactString(readErr.Error()))
	}
	if len(body) > maxAPIResponseBytes {
		return fmt.Errorf("%w: response body exceeds %d bytes", ErrAPIRequest, maxAPIResponseBytes)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return c.parseAPIError(resp.StatusCode, body)
	}
	if respTarget == nil || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := jsonv2.Unmarshal(body, respTarget); err != nil {
		return fmt.Errorf("%w: decode response: %s", ErrAPIRequest, c.redactString(err.Error()))
	}
	return nil
}

func (c *APIClient) newRequest(
	ctx context.Context,
	method, path string,
	query url.Values,
	body io.Reader,
) (*http.Request, error) {
	fullURL := c.baseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, fmt.Errorf("%w: build request: %s", ErrAPIRequest, c.redactString(err.Error()))
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

func (c *APIClient) parseAPIError(statusCode int, body []byte) error {
	var parsed apiErrorBody
	if len(body) > 0 && jsonv2.Unmarshal(body, &parsed) == nil && (parsed.Code != "" || parsed.Message != "") {
		return &APIError{
			StatusCode: statusCode,
			Code:       c.redactString(strings.TrimSpace(parsed.Code)),
			Message:    c.redactString(strings.TrimSpace(parsed.Message)),
		}
	}
	fallback := strings.TrimSpace(string(body))
	if fallback == "" {
		fallback = http.StatusText(statusCode)
	}
	if len(fallback) > 512 {
		fallback = fallback[:512]
	}
	return &APIError{
		StatusCode: statusCode,
		Message:    c.redactString(fallback),
	}
}

func (c *APIClient) redactString(raw string) string {
	cleaned := redact.Text(raw)
	if c != nil && c.token != "" {
		cleaned = strings.ReplaceAll(cleaned, c.token, redact.Placeholder)
	}
	return cleaned
}

type sseFrameState struct {
	eventType  string
	eventID    string
	dataLines  []string
	eventBytes int
}

func (s *sseFrameState) hasContent() bool {
	return len(s.dataLines) > 0 || s.eventType != ""
}

func (s *sseFrameState) emit(onEvent func(SSEEvent) error) error {
	ev := SSEEvent{
		Event: s.eventType,
		Data:  strings.Join(s.dataLines, "\n"),
		ID:    s.eventID,
	}
	s.eventType = ""
	s.dataLines = s.dataLines[:0]
	s.eventBytes = 0
	return onEvent(ev)
}

func (s *sseFrameState) applyLine(line string) error {
	if strings.HasPrefix(line, ":") {
		return nil
	}
	field, value, hasColon := strings.Cut(line, ":")
	if !hasColon {
		field = line
		value = ""
	} else {
		value = strings.TrimPrefix(value, " ")
	}
	switch field {
	case "event":
		s.eventType = value
	case "id":
		if !strings.ContainsRune(value, 0) {
			s.eventID = value
		}
	case "data":
		s.eventBytes += len(value) + 1
		if s.eventBytes > maxSSEEventBytes {
			return fmt.Errorf("%w: SSE event exceeds %d bytes", ErrAPIRequest, maxSSEEventBytes)
		}
		s.dataLines = append(s.dataLines, value)
	}
	return nil
}

func readSSEStream(
	ctx context.Context,
	r io.Reader,
	onEvent func(SSEEvent) error,
	redactFn func(string) string,
) error {
	br := bufio.NewReaderSize(r, 16*1024)
	var state sseFrameState
	for {
		line, err := readBoundedLine(br, maxSSELineBytes)
		if err != nil {
			return handleSSEReadError(ctx, err, &state, onEvent, redactFn)
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if line == "" {
			if state.hasContent() {
				if cbErr := state.emit(onEvent); cbErr != nil {
					return cbErr
				}
			}
			continue
		}
		if applyErr := state.applyLine(line); applyErr != nil {
			return applyErr
		}
	}
}

func handleSSEReadError(
	ctx context.Context,
	readErr error,
	state *sseFrameState,
	onEvent func(SSEEvent) error,
	redactFn func(string) string,
) error {
	if errors.Is(readErr, io.EOF) {
		if state.hasContent() {
			return state.emit(onEvent)
		}
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: read SSE stream: %s", ErrAPIRequest, redactFn(readErr.Error()))
}

func readBoundedLine(br *bufio.Reader, maxBytes int) (string, error) {
	var buf []byte
	for {
		if maxBytes-len(buf) < br.Size() {
			return readBoundedLineTail(br, buf, maxBytes)
		}
		frag, isPrefix, err := br.ReadLine()
		if err != nil {
			if errors.Is(err, io.EOF) && len(buf) > 0 {
				return string(buf), nil
			}
			return "", err
		}
		if len(buf)+len(frag) > maxBytes {
			return "", fmt.Errorf("SSE line exceeds %d bytes", maxBytes)
		}
		buf = append(buf, frag...)
		if !isPrefix {
			return string(buf), nil
		}
	}
}

func readBoundedLineTail(br *bufio.Reader, buf []byte, maxBytes int) (string, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) && len(buf) > 0 {
				return string(buf), nil
			}
			return "", err
		}
		if b == '\n' {
			if len(buf) > 0 && buf[len(buf)-1] == '\r' {
				buf = buf[:len(buf)-1]
			}
			return string(buf), nil
		}
		if len(buf) >= maxBytes {
			return "", fmt.Errorf("SSE line exceeds %d bytes", maxBytes)
		}
		buf = append(buf, b)
	}
}
