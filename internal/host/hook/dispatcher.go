package hook

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
)

var _ ports.HookDispatcher = (*Dispatcher)(nil)

const (
	DefaultShellTimeout         = 30 * time.Second
	DefaultWebhookTimeout       = 10 * time.Second
	DefaultWebhookMaxRetries    = 3
	DefaultWebhookRetryBaseWait = 500 * time.Millisecond
	DefaultQueueSize            = 256
	DefaultWorkers              = 4

	defaultDialTimeout    = 10 * time.Second
	defaultDialKeepAlive  = 30 * time.Second
	defaultIdleTimeout    = 60 * time.Second
	defaultMaxIdleConns   = 32
	maxWebhookRetryWait   = 30 * time.Second
	defaultShellWaitDelay = 2 * time.Second
)

type Config struct {
	Clock        ports.Clock
	Logger       *slog.Logger
	Scripts      map[fsm.HookKind]string
	ShellTimeout time.Duration `json:"-" yaml:"-"`
	Webhooks     []WebhookTarget
	QueueSize    int
	Workers      int
	HTTPClient   *http.Client `json:"-" yaml:"-"`
	Env          ports.EnvPort
}

type RetryPolicy struct {
	explicit bool
	count    uint
}

func DefaultRetries() RetryPolicy {
	return RetryPolicy{}
}

func NoRetries() RetryPolicy {
	return RetryPolicy{explicit: true, count: 0}
}

func FixedRetries(n uint) RetryPolicy {
	return RetryPolicy{explicit: true, count: n}
}

func (p RetryPolicy) IsDefault() bool {
	return !p.explicit
}

func (p RetryPolicy) Retries() int {
	if !p.explicit {
		return DefaultWebhookMaxRetries
	}
	if p.count > math.MaxInt {
		return math.MaxInt
	}
	return int(p.count)
}

type WebhookTarget struct {
	URL           string
	Secret        secret.Box
	Headers       map[string]string
	Events        []fsm.HookKind
	Timeout       time.Duration `json:"-" yaml:"-"`
	RetryPolicy   RetryPolicy
	RetryBaseWait time.Duration `json:"-" yaml:"-"`
}

type compiledWebhook struct {
	url           string
	redactedURL   string
	secret        secret.Box
	headers       map[string]string
	events        map[fsm.HookKind]struct{}
	timeout       time.Duration
	maxRetries    int
	retryBaseWait time.Duration
}

func (w *compiledWebhook) matches(kind fsm.HookKind) bool {
	if len(w.events) == 0 {
		return true
	}
	_, ok := w.events[kind]
	return ok
}

type dispatcherSnapshot struct {
	scripts      map[fsm.HookKind]string
	shellTimeout time.Duration
	webhooks     []*compiledWebhook
}

func (s *dispatcherSnapshot) hasTargets(kind fsm.HookKind) bool {
	if s == nil {
		return false
	}
	if _, ok := s.scripts[kind]; ok {
		return true
	}
	for _, w := range s.webhooks {
		if w.matches(kind) {
			return true
		}
	}
	return false
}

type dispatchItem struct {
	seq  uint64
	ev   ports.HookEvent
	snap *dispatcherSnapshot
}

type flushWaiter struct {
	maxSeq uint64
	ch     chan struct{}
	done   bool
}

//kakera:opaque
//kakera:failclosed
type Dispatcher struct {
	clock      ports.Clock
	logger     *slog.Logger
	env        ports.EnvPort
	httpClient *http.Client
	ownTrans   *http.Transport
	queue      chan dispatchItem
	nursery    *conc.Nursery
	closeCh    chan struct{}

	mu             sync.Mutex
	valid          bool
	closed         bool
	snap           *dispatcherSnapshot
	nextSeq        uint64
	pending        map[uint64]struct{}
	waiters        []*flushWaiter
	waitersChanged chan struct{}
}

func NewDispatcher(cfg Config) (*Dispatcher, error) {
	if cfg.Clock == nil {
		return nil, fmt.Errorf("%w: Clock is required", ErrInvalidConfig)
	}
	shellTimeout, queueSize, workers, err := normalizeDispatcherDefaults(cfg)
	if err != nil {
		return nil, err
	}
	scripts, err := compileScripts(cfg.Scripts)
	if err != nil {
		return nil, err
	}
	webhooks, err := compileWebhooks(cfg.Webhooks)
	if err != nil {
		return nil, err
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	httpClient := cfg.HTTPClient
	var ownTrans *http.Transport
	if httpClient == nil {
		ownTrans = newWebhookTransport()
		httpClient = &http.Client{Transport: ownTrans}
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		if ownTrans != nil {
			ownTrans.CloseIdleConnections()
		}
		return nil, fmt.Errorf("%w: create worker nursery: %w", ErrInvalidConfig, err)
	}

	d := &Dispatcher{
		clock:      cfg.Clock,
		logger:     logger,
		env:        cfg.Env,
		httpClient: httpClient,
		ownTrans:   ownTrans,
		queue:      make(chan dispatchItem, queueSize),
		nursery:    nursery,
		closeCh:    make(chan struct{}),
		valid:      true,
		snap: &dispatcherSnapshot{
			scripts:      scripts,
			shellTimeout: shellTimeout,
			webhooks:     webhooks,
		},
		pending:        make(map[uint64]struct{}),
		waitersChanged: make(chan struct{}),
	}

	for range workers {
		if err := d.nursery.Go(d.runWorker); err != nil {
			_ = d.nursery.Close()
			if ownTrans != nil {
				ownTrans.CloseIdleConnections()
			}
			return nil, fmt.Errorf("%w: start worker: %w", ErrInvalidConfig, err)
		}
	}
	return d, nil
}

func (d *Dispatcher) IsValid() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.valid && !d.closed
}

func (d *Dispatcher) UpdateTargets(
	scripts map[fsm.HookKind]string,
	shellTimeout time.Duration,
	webhooks []WebhookTarget,
) error {
	if d == nil {
		return ErrInvalidDispatcher
	}
	normTimeout, err := normalizeShellTimeout(shellTimeout)
	if err != nil {
		return err
	}
	compiledScripts, err := compileScripts(scripts)
	if err != nil {
		return err
	}
	compiledWebhooks, err := compileWebhooks(webhooks)
	if err != nil {
		return err
	}
	next := &dispatcherSnapshot{
		scripts:      compiledScripts,
		shellTimeout: normTimeout,
		webhooks:     compiledWebhooks,
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrDispatcherClosed
	}
	if !d.valid {
		return ErrInvalidDispatcher
	}
	d.snap = next
	return nil
}

func (d *Dispatcher) Dispatch(ctx context.Context, ev ports.HookEvent) error {
	if d == nil {
		return ErrInvalidDispatcher
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if err := ev.Validate(); err != nil {
		return err
	}
	redacted := ev.Redacted()
	if err := ctx.Err(); err != nil {
		return err
	}

	seq, snap, err := d.beginDispatch(redacted.Hook)
	if err != nil {
		return err
	}
	if snap == nil {
		return nil
	}

	item := dispatchItem{seq: seq, ev: redacted, snap: snap}
	select {
	case d.queue <- item:
		return nil
	case <-d.closeCh:
		d.markDone(seq)
		return ErrDispatcherClosed
	case <-ctx.Done():
		d.markDone(seq)
		return ctx.Err()
	}
}

func (d *Dispatcher) Flush(ctx context.Context) error {
	if d == nil {
		return ErrInvalidDispatcher
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	waiter, err := d.registerFlushWaiter()
	if err != nil {
		return err
	}
	if waiter == nil {
		return nil
	}

	select {
	case <-waiter.ch:
		return nil
	case <-d.closeCh:
		d.removeWaiter(waiter)
		return ErrDispatcherClosed
	case <-ctx.Done():
		d.removeWaiter(waiter)
		return ctx.Err()
	}
}

func (d *Dispatcher) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	if !d.valid && !d.closed {
		d.mu.Unlock()
		return nil
	}
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.valid = false
	close(d.closeCh)
	d.mu.Unlock()

	nurseryErr := d.nursery.Close()

	d.mu.Lock()
	clear(d.pending)
	for _, w := range d.waiters {
		if !w.done {
			w.done = true
			close(w.ch)
		}
	}
	d.waiters = nil
	if d.waitersChanged != nil {
		close(d.waitersChanged)
		d.waitersChanged = nil
	}
	old := d.snap
	d.snap = nil
	if old != nil {
		for _, target := range old.webhooks {
			target.secret = secret.None()
		}
	}
	d.mu.Unlock()

	if d.ownTrans != nil {
		d.ownTrans.CloseIdleConnections()
	}
	return nurseryErr
}

func (d *Dispatcher) beginDispatch(kind fsm.HookKind) (seq uint64, snap *dispatcherSnapshot, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, nil, ErrDispatcherClosed
	}
	if !d.valid {
		return 0, nil, ErrInvalidDispatcher
	}
	snap = d.snap
	if !snap.hasTargets(kind) {
		return 0, nil, nil
	}
	d.nextSeq++
	seq = d.nextSeq
	d.pending[seq] = struct{}{}
	return seq, snap, nil
}

func (d *Dispatcher) registerFlushWaiter() (*flushWaiter, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, ErrDispatcherClosed
	}
	if !d.valid {
		return nil, ErrInvalidDispatcher
	}
	targetSeq := d.nextSeq
	if d.minPendingLocked() > targetSeq {
		return nil, nil
	}
	w := &flushWaiter{
		maxSeq: targetSeq,
		ch:     make(chan struct{}),
	}
	d.waiters = append(d.waiters, w)
	if d.waitersChanged != nil {
		close(d.waitersChanged)
		d.waitersChanged = make(chan struct{})
	}
	return w, nil
}

func (d *Dispatcher) removeWaiter(target *flushWaiter) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, w := range d.waiters {
		if w == target {
			d.waiters = slices.Delete(d.waiters, i, i+1)
			return
		}
	}
}

func (d *Dispatcher) markDone(seq uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.pending, seq)
	if len(d.waiters) == 0 {
		return
	}
	minPending := d.minPendingLocked()
	remaining := d.waiters[:0]
	for _, w := range d.waiters {
		if minPending > w.maxSeq {
			if !w.done {
				w.done = true
				close(w.ch)
			}
			continue
		}
		remaining = append(remaining, w)
	}
	d.waiters = remaining
}

func (d *Dispatcher) minPendingLocked() uint64 {
	if len(d.pending) == 0 {
		return math.MaxUint64
	}
	minSeq := uint64(math.MaxUint64)
	for seq := range d.pending {
		if seq < minSeq {
			minSeq = seq
		}
	}
	return minSeq
}

func (d *Dispatcher) runWorker(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case item := <-d.queue:
			if ctx.Err() != nil {
				d.markDone(item.seq)
				return nil
			}
			d.processItem(ctx, item)
		}
	}
}

func (d *Dispatcher) processItem(ctx context.Context, item dispatchItem) {
	defer d.markDone(item.seq)
	snap := item.snap
	if snap == nil {
		return
	}
	if scriptPath, ok := snap.scripts[item.ev.Hook]; ok {
		d.runShellHook(ctx, scriptPath, snap.shellTimeout, item.ev)
	}
	if ctx.Err() != nil {
		return
	}
	var payload []byte
	for _, target := range snap.webhooks {
		if ctx.Err() != nil {
			return
		}
		if !target.matches(item.ev.Hook) {
			continue
		}
		if payload == nil {
			encoded, err := encodeWebhookPayload(item.ev)
			if err != nil {
				d.logger.Warn("hook: failed to encode webhook payload",
					slog.String("hook", item.ev.Hook.String()),
					slog.String("task_id", item.ev.TaskID.String()),
					slog.String("err", redact.Text(err.Error())),
				)
				return
			}
			payload = encoded
		}
		d.deliverWebhook(ctx, target, item.ev, payload)
	}
}

func normalizeShellTimeout(d time.Duration) (time.Duration, error) {
	if d < 0 {
		return 0, fmt.Errorf("%w: negative ShellTimeout %s", ErrInvalidConfig, d)
	}
	if d == 0 {
		return DefaultShellTimeout, nil
	}
	return d, nil
}

func normalizeDispatcherDefaults(cfg Config) (shellTimeout time.Duration, queueSize, workers int, err error) {
	shellTimeout, err = normalizeShellTimeout(cfg.ShellTimeout)
	if err != nil {
		return 0, 0, 0, err
	}
	if cfg.QueueSize < 0 {
		return 0, 0, 0, fmt.Errorf("%w: negative QueueSize %d", ErrInvalidConfig, cfg.QueueSize)
	}
	queueSize = cfg.QueueSize
	if queueSize == 0 {
		queueSize = DefaultQueueSize
	}
	if cfg.Workers < 0 {
		return 0, 0, 0, fmt.Errorf("%w: negative Workers %d", ErrInvalidConfig, cfg.Workers)
	}
	workers = cfg.Workers
	if workers == 0 {
		workers = DefaultWorkers
	}
	return shellTimeout, queueSize, workers, nil
}

func compileScripts(raw map[fsm.HookKind]string) (map[fsm.HookKind]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[fsm.HookKind]string, len(raw))
	for kind, path := range raw {
		if !kind.IsValid() {
			return nil, fmt.Errorf("%w: invalid script hook kind %v", ErrInvalidConfig, kind)
		}
		if strings.ContainsAny(path, "\x00\r\n") {
			return nil, fmt.Errorf("%w: script path for %s contains control characters", ErrInvalidConfig, kind)
		}
		trimmed := strings.TrimSpace(path)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: empty script path for %s", ErrInvalidConfig, kind)
		}
		out[kind] = trimmed
	}
	return out, nil
}

func compileWebhooks(raw []WebhookTarget) ([]*compiledWebhook, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]*compiledWebhook, 0, len(raw))
	for i, target := range raw {
		compiled, err := compileSingleWebhook(i, target)
		if err != nil {
			return nil, err
		}
		out = append(out, compiled)
	}
	return out, nil
}

func compileSingleWebhook(idx int, target WebhookTarget) (*compiledWebhook, error) {
	parsedURL, err := validateWebhookURL(idx, target.URL)
	if err != nil {
		return nil, err
	}
	if target.Timeout < 0 {
		return nil, fmt.Errorf("%w: webhook[%d] negative timeout %s", ErrInvalidConfig, idx, target.Timeout)
	}
	timeout := target.Timeout
	if timeout == 0 {
		timeout = DefaultWebhookTimeout
	}
	maxRetries := target.RetryPolicy.Retries()
	if target.RetryBaseWait < 0 {
		return nil, fmt.Errorf("%w: webhook[%d] negative retry base wait %s", ErrInvalidConfig, idx, target.RetryBaseWait)
	}
	retryBase := target.RetryBaseWait
	if retryBase == 0 {
		retryBase = DefaultWebhookRetryBaseWait
	}
	headers, err := validateWebhookHeaders(idx, target.Headers)
	if err != nil {
		return nil, err
	}
	events, err := compileWebhookEvents(idx, target.Events)
	if err != nil {
		return nil, err
	}
	return &compiledWebhook{
		url:           parsedURL,
		redactedURL:   redact.URL(parsedURL),
		secret:        target.Secret,
		headers:       headers,
		events:        events,
		timeout:       timeout,
		maxRetries:    maxRetries,
		retryBaseWait: retryBase,
	}, nil
}

func validateWebhookURL(idx int, raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: webhook[%d] URL contains control characters", ErrInvalidConfig, idx)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: webhook[%d] empty URL", ErrInvalidConfig, idx)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return "", fmt.Errorf("%w: webhook[%d] invalid URL %q", ErrInvalidConfig, idx, redact.URL(trimmed))
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: webhook[%d] unsupported URL scheme in %q", ErrInvalidConfig, idx, redact.URL(trimmed))
	}
	if port := u.Port(); port != "" {
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return "", fmt.Errorf("%w: webhook[%d] invalid port in %q", ErrInvalidConfig, idx, redact.URL(trimmed))
		}
	}
	return u.String(), nil
}

func validateWebhookHeaders(idx int, raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		tk := strings.TrimSpace(k)
		if tk == "" || strings.ContainsAny(tk, "\x00\r\n:") || strings.ContainsAny(v, "\x00\r\n") {
			return nil, fmt.Errorf("%w: webhook[%d] invalid custom header", ErrInvalidConfig, idx)
		}
		out[tk] = v
	}
	return maps.Clone(out), nil
}

func compileWebhookEvents(idx int, raw []fsm.HookKind) (map[fsm.HookKind]struct{}, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[fsm.HookKind]struct{}, len(raw))
	for _, kind := range raw {
		if !kind.IsValid() {
			return nil, fmt.Errorf("%w: webhook[%d] invalid event filter hook kind %v", ErrInvalidConfig, idx, kind)
		}
		out[kind] = struct{}{}
	}
	return out, nil
}

func newWebhookTransport() *http.Transport {
	return &http.Transport{
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   true,
		DialContext:         (&net.Dialer{Timeout: defaultDialTimeout, KeepAlive: defaultDialKeepAlive}).DialContext,
		TLSHandshakeTimeout: defaultDialTimeout,
		IdleConnTimeout:     defaultIdleTimeout,
		MaxIdleConns:        defaultMaxIdleConns,
		MaxIdleConnsPerHost: defaultMaxIdleConns,
	}
}
