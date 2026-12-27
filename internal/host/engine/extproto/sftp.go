package extproto

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	defaultSFTPReadChunk = 32 * kiB
	minSFTPReadChunk     = 4 * kiB
	maxSFTPReadChunk     = 256 * kiB

	DefaultSFTPPipelineDepth = 16
	minSFTPPipelineDepth     = 1
	maxSFTPPipelineDepth     = 64
)

type SFTPConfig struct {
	BaseConfig
	HostKeyCallback      ssh.HostKeyCallback
	Username             string
	Password             secret.Box
	PrivateKey           secret.Box
	PrivateKeyPassphrase secret.Box
	ReadChunkSize        int
	PipelineDepth        int
}

// sftpConfigSnapshot uses RWMutex instead of atomic.Pointer because kakeravet/secretguard forbids generic wrappers around secret.Box.
type sftpConfigSnapshot struct {
	hostKeyCallback      ssh.HostKeyCallback
	username             string
	password             secret.Box
	privateKey           secret.Box
	privateKeyPassphrase secret.Box
	readChunkSize        int
	pipelineDepth        int
}

//kakera:opaque
//kakera:failclosed
type PreparedSFTPUpdate struct {
	initialized bool
	mu          sync.Mutex
	consumed    bool
	eng         *SFTPEngine
	staged      sftpConfigSnapshot
}

func (p *PreparedSFTPUpdate) IsValid() bool {
	if p == nil || !p.initialized {
		return false
	}
	p.mu.Lock()
	valid := !p.consumed && p.eng != nil
	p.mu.Unlock()
	return valid
}

func (p *PreparedSFTPUpdate) consume() (*SFTPEngine, sftpConfigSnapshot, bool) {
	if p == nil || !p.initialized {
		return nil, sftpConfigSnapshot{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.consumed || p.eng == nil {
		return nil, sftpConfigSnapshot{}, false
	}
	p.consumed = true
	eng := p.eng
	staged := p.staged
	p.eng = nil
	p.staged = sftpConfigSnapshot{}
	return eng, staged, true
}

func (p *PreparedSFTPUpdate) Abort() {
	_, _, _ = p.consume()
}

func (p *PreparedSFTPUpdate) Commit() error {
	eng, staged, ok := p.consume()
	if !ok {
		return fmt.Errorf("%w: prepared SFTP update is invalid or already consumed", ErrInvalidConfig)
	}
	return eng.commitPrepared(staged)
}

//kakera:opaque
//kakera:failclosed
type SFTPEngine struct {
	base  BaseConfig
	mu    sync.RWMutex
	snap  *sftpConfigSnapshot
	life  engineLifecycle
	valid bool
}

var (
	_ ports.ProtocolEngine                   = (*SFTPEngine)(nil)
	_ ports.GlobalDownloadLimiterAwareEngine = (*SFTPEngine)(nil)
)

func NewSFTPEngine(cfg SFTPConfig) (*SFTPEngine, error) {
	base, err := validateBaseConfig(cfg.BaseConfig)
	if err != nil {
		return nil, err
	}
	snap, err := validateAndNormalizeSFTPConfig(cfg)
	if err != nil {
		return nil, err
	}

	return &SFTPEngine{
		base:  base,
		snap:  &snap,
		life:  newEngineLifecycle(),
		valid: true,
	}, nil
}

func ValidateSFTPConfig(cfg SFTPConfig) error {
	_, err := prepareSFTPSnapshot(cfg)
	return err
}

func (e *SFTPEngine) PrepareUpdate(cfg SFTPConfig) (*PreparedSFTPUpdate, error) {
	if err := e.checkUsable(); err != nil {
		return nil, err
	}
	staged, err := prepareSFTPSnapshot(cfg)
	if err != nil {
		return nil, err
	}
	return &PreparedSFTPUpdate{
		initialized: true,
		eng:         e,
		staged:      staged,
	}, nil
}

func (e *SFTPEngine) UpdateConfig(cfg SFTPConfig) error {
	prepared, err := e.PrepareUpdate(cfg)
	if err != nil {
		return err
	}
	return prepared.Commit()
}

func (e *SFTPEngine) commitPrepared(staged sftpConfigSnapshot) error {
	if err := e.checkUsable(); err != nil {
		return err
	}
	e.mu.Lock()
	if e.life.closed.Load() || e.snap == nil {
		e.mu.Unlock()
		return ErrEngineClosed
	}
	next := staged
	e.snap = &next
	e.mu.Unlock()
	return nil
}

func (e *SFTPEngine) currentSnapshot() *sftpConfigSnapshot {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	snap := e.snap
	e.mu.RUnlock()
	return snap
}

func validateAndNormalizeSFTPConfig(cfg SFTPConfig) (sftpConfigSnapshot, error) {
	if cfg.HostKeyCallback == nil {
		return sftpConfigSnapshot{}, fmt.Errorf("%w: %w: %w", ErrInvalidConfig, ErrHostKeyRequired, ports.ErrInvalidArgument)
	}
	if hasControlChars(cfg.Username) {
		return sftpConfigSnapshot{}, fmt.Errorf("%w: %w: SFTP Username contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if cfg.PrivateKeyPassphrase.IsValid() && !cfg.PrivateKey.IsValid() {
		return sftpConfigSnapshot{}, fmt.Errorf("%w: %w: PrivateKeyPassphrase requires PrivateKey", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if cfg.ReadChunkSize < 0 {
		return sftpConfigSnapshot{}, fmt.Errorf("%w: %w: ReadChunkSize must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if cfg.PipelineDepth < 0 {
		return sftpConfigSnapshot{}, fmt.Errorf("%w: %w: PipelineDepth must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	}

	chunkSize := cfg.ReadChunkSize
	if chunkSize == 0 {
		chunkSize = defaultSFTPReadChunk
	}
	chunkSize = min(max(chunkSize, minSFTPReadChunk), maxSFTPReadChunk)

	pipelineDepth := cfg.PipelineDepth
	if pipelineDepth == 0 {
		pipelineDepth = DefaultSFTPPipelineDepth
	}
	pipelineDepth = min(max(pipelineDepth, minSFTPPipelineDepth), maxSFTPPipelineDepth)

	return sftpConfigSnapshot{
		hostKeyCallback:      cfg.HostKeyCallback,
		username:             cfg.Username,
		password:             cfg.Password,
		privateKey:           cfg.PrivateKey,
		privateKeyPassphrase: cfg.PrivateKeyPassphrase,
		readChunkSize:        chunkSize,
		pipelineDepth:        pipelineDepth,
	}, nil
}

func prepareSFTPSnapshot(cfg SFTPConfig) (sftpConfigSnapshot, error) {
	snap, err := validateAndNormalizeSFTPConfig(cfg)
	if err != nil {
		return sftpConfigSnapshot{}, err
	}
	if snap.privateKey.IsValid() {
		if _, err := parseSSHSigner(snap.privateKey, snap.privateKeyPassphrase); err != nil {
			return sftpConfigSnapshot{}, fmt.Errorf("%w: %w: invalid SFTP PrivateKey: %s", ErrInvalidConfig, ports.ErrInvalidArgument, redact.Error(err))
		}
	}
	return snap, nil
}

func (e *SFTPEngine) IsValid() bool {
	return e != nil && e.valid && !e.life.closed.Load()
}

func (e *SFTPEngine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	if !e.IsValid() {
		return ErrEngineClosed
	}
	e.life.setGlobalDownloadLimiter(lim)
	return nil
}

func (e *SFTPEngine) Protocol() task.Protocol {
	return task.ProtocolSFTP
}

func (e *SFTPEngine) CanHandle(uri string) bool {
	auth, rest, ok := splitAuthorityScheme(uri, "sftp://")
	return ok && auth != "" && len(rest) >= 1 && rest[0] == '/'
}

func (e *SFTPEngine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	if err := e.checkUsable(); err != nil {
		return nil, err
	}
	return startSession(ctx, e.base, task.ProtocolSFTP, e.CanHandle, &e.life, t, opts, cb, e.runTransfer)
}

func (e *SFTPEngine) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
	defer cancel()
	return e.CloseContext(ctx)
}

func (e *SFTPEngine) CloseContext(ctx context.Context) error {
	if e == nil || !e.valid {
		return nil
	}
	err := e.life.closeAll(ctx)
	e.mu.Lock()
	e.snap = nil
	e.mu.Unlock()
	return err
}

func (e *SFTPEngine) checkUsable() error {
	if e == nil || !e.valid {
		return ErrInvalidEngine
	}
	if e.life.closed.Load() {
		return ErrEngineClosed
	}
	return nil
}

type sftpTarget struct {
	hostPort      string
	remotePath    string
	isExplicitDir bool
	username      string
	urlPassBox    secret.Box
}

func (e *SFTPEngine) parseTarget(snap *sftpConfigSnapshot, rawURI string) (*sftpTarget, error) {
	if snap == nil {
		return nil, ErrEngineClosed
	}
	u, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(u.Scheme, "sftp") || u.Host == "" {
		return nil, wrapRedactedErr(ErrUnsupportedURI, "invalid SFTP URI", err)
	}
	hostname := u.Hostname()
	port := u.Port()
	if port == "" {
		port = "22"
	}
	remotePath := u.Path
	if remotePath == "" || !strings.HasPrefix(remotePath, "/") {
		return nil, wrapRedactedErr(ErrUnsupportedURI, "SFTP URI missing remote path", nil)
	}
	if hasControlChars(remotePath) {
		return nil, wrapRedactedErr(ErrUnsupportedURI, "SFTP remote path contains control characters", nil)
	}

	tgt := &sftpTarget{
		hostPort:      net.JoinHostPort(hostname, port),
		remotePath:    remotePath,
		isExplicitDir: remotePath == "/" || strings.HasSuffix(remotePath, "/"),
		username:      snap.username,
	}
	if u.User != nil {
		if un := u.User.Username(); un != "" {
			tgt.username = un
		}
		if pw, hasPW := u.User.Password(); hasPW {
			tgt.urlPassBox = secret.New(pw)
		}
	}
	if tgt.username == "" {
		return nil, wrapRedactedErr(ErrAuthFailed, "SFTP username is required", nil)
	}
	return tgt, nil
}

func (e *SFTPEngine) runTransfer(ctx context.Context, s *Session) error {
	snap := e.currentSnapshot()
	if snap == nil || e.life.closed.Load() {
		return ErrEngineClosed
	}
	rawURI := s.primaryURI()
	tgt, err := e.parseTarget(snap, rawURI)
	if err != nil {
		return err
	}

	authMethods, err := e.buildSSHAuthMethods(snap, tgt)
	if err != nil {
		return err
	}
	if len(authMethods) == 0 {
		return wrapRedactedErr(ErrAuthFailed, "SFTP requires password or private key authentication", nil)
	}

	dialTimeout := connectTimeoutFor(s.currentOptions())
	rawSess, err := e.openRawSFTPSession(ctx, snap, tgt, authMethods, dialTimeout, rawURI, 0, false)
	if err != nil {
		return err
	}
	initial := &sftpInitialSessionHolder{raw: rawSess}
	defer initial.closeUnused(ctx)

	if tgt.isExplicitDir {
		return e.runSFTPRecursive(ctx, s, initial, snap, tgt, authMethods, dialTimeout, rawURI)
	}
	return e.runSFTPAutoDetectTarget(ctx, s, initial, snap, tgt, authMethods, dialTimeout, rawURI)
}

func (e *SFTPEngine) runSFTPAutoDetectTarget(
	ctx context.Context,
	s *Session,
	initial *sftpInitialSessionHolder,
	snap *sftpConfigSnapshot,
	tgt *sftpTarget,
	authMethods []ssh.AuthMethod,
	dialTimeout time.Duration,
	rawURI string,
) error {
	wire := initial.peekWire()
	handle, openErr := wire.openRead(tgt.remotePath)
	if openErr != nil {
		if ctx.Err() != nil || errors.Is(openErr, ErrRemoteNotFound) {
			return openErr
		}
		// Some SFTP servers reject SSH_FXP_OPEN on directories; fall back to STAT to detect directories.
		statAttrs, statErr := wire.stat(tgt.remotePath)
		if statErr == nil && statAttrs.isDir() {
			return e.runSFTPRecursive(ctx, s, initial, snap, tgt, authMethods, dialTimeout, rawURI)
		}
		return openErr
	}

	attrs, statErr := wire.fstat(handle)
	if statErr != nil {
		closeWireHandleBestEffort(ctx, wire, handle)
		return statErr
	}
	if attrs.isDir() {
		closeWireHandleBestEffort(ctx, wire, handle)
		return e.runSFTPRecursive(ctx, s, initial, snap, tgt, authMethods, dialTimeout, rawURI)
	}
	if attrs.hasMode && !attrs.isRegular() {
		closeWireHandleBestEffort(ctx, wire, handle)
		return wrapRedactedErr(ErrProtocol, "SFTP remote target is not a regular file or directory", nil)
	}
	return e.runSFTPRegularFile(ctx, s, initial, snap, tgt, authMethods, dialTimeout, rawURI, handle, attrs)
}

func (e *SFTPEngine) runSFTPRegularFile(
	ctx context.Context,
	s *Session,
	initial *sftpInitialSessionHolder,
	snap *sftpConfigSnapshot,
	tgt *sftpTarget,
	authMethods []ssh.AuthMethod,
	dialTimeout time.Duration,
	rawURI string,
	handle []byte,
	attrs sftpFileAttrs,
) error {
	wire := initial.peekWire()
	meta := buildSFTPRemoteResource(tgt.remotePath, attrs)
	if meta.TotalLength < 0 {
		resumeOffset, alreadyComplete, err := s.prepareTransfer(ctx, meta)
		if err != nil || alreadyComplete {
			closeWireHandleBestEffort(ctx, wire, handle)
			return err
		}
		initial.setAdoptedHandle(handle, tgt.remotePath)
		return e.streamSFTP(ctx, snap, s, wire, handle, resumeOffset, meta.TotalLength)
	}

	plan, alreadyComplete, err := s.prepareSingleFilePlan(ctx, meta, tgt.remotePath)
	if err != nil || alreadyComplete {
		closeWireHandleBestEffort(ctx, wire, handle)
		return err
	}
	initial.setAdoptedHandle(handle, tgt.remotePath)
	factory := e.newSFTPWorkerFactory(initial, snap, tgt, authMethods, dialTimeout, rawURI)
	return s.runTransferPlan(ctx, plan, factory, nil)
}

func closeWireHandleBestEffort(ctx context.Context, wire *sftpWireClient, handle []byte) {
	if ctx.Err() == nil && wire != nil && len(handle) > 0 {
		_ = wire.closeHandle(handle)
	}
}

func (e *SFTPEngine) runSFTPRecursive(
	ctx context.Context,
	s *Session,
	initial *sftpInitialSessionHolder,
	snap *sftpConfigSnapshot,
	tgt *sftpTarget,
	authMethods []ssh.AuthMethod,
	dialTimeout time.Duration,
	rawURI string,
) error {
	entries, err := listSFTPRecursive(ctx, initial.peekWire(), tgt.remotePath, e.base.MaxRecursiveDepth, e.base.MaxRecursiveFiles, e.base.MaxListingBytes)
	if err != nil {
		return err
	}
	factory := e.newSFTPWorkerFactory(initial, snap, tgt, authMethods, dialTimeout, rawURI)
	return s.runRecursivePlan(ctx, "", entries, factory)
}

func (e *SFTPEngine) openRawSFTPSession(
	ctx context.Context,
	snap *sftpConfigSnapshot,
	tgt *sftpTarget,
	authMethods []ssh.AuthMethod,
	timeout time.Duration,
	rawURI string,
	workerID int,
	retryableDial bool,
) (*sftpRawSession, error) {
	sshClient, closeNet, err := e.dialSSH(ctx, snap, tgt, authMethods, timeout, rawURI)
	if err != nil {
		return nil, mapSecondarySFTPConnectErr(ctx, err, workerID, retryableDial)
	}

	sshSess, err := sshClient.NewSession()
	if err != nil {
		_ = sshClient.Close()
		closeNet()
		return nil, mapSecondarySFTPSessionErr(ctx, "open SSH session", err, workerID, retryableDial)
	}

	stdin, err := sshSess.StdinPipe()
	if err != nil {
		_ = sshSess.Close()
		_ = sshClient.Close()
		closeNet()
		return nil, mapSecondarySFTPSessionErr(ctx, "SSH stdin pipe", err, workerID, retryableDial)
	}
	stdout, err := sshSess.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		_ = sshSess.Close()
		_ = sshClient.Close()
		closeNet()
		return nil, mapSecondarySFTPSessionErr(ctx, "SSH stdout pipe", err, workerID, retryableDial)
	}
	if err := sshSess.RequestSubsystem("sftp"); err != nil {
		_ = stdin.Close()
		_ = sshSess.Close()
		_ = sshClient.Close()
		closeNet()
		return nil, mapSecondarySFTPSessionErr(ctx, "request SSH sftp subsystem", err, workerID, retryableDial)
	}

	closeOnce := sync.OnceFunc(func() {
		_ = stdin.Close()
		_ = sshSess.Close()
		_ = sshClient.Close()
		closeNet()
	})
	wire := newSFTPWireClient(stdout, stdin)
	if err := wire.init(); err != nil {
		closeOnce()
		return nil, mapSecondarySFTPSessionErr(ctx, "SFTP INIT failed", err, workerID, retryableDial)
	}

	return &sftpRawSession{
		sshClient: sshClient,
		closeNet:  closeNet,
		sshSess:   sshSess,
		stdin:     stdin,
		stdout:    stdout,
		wire:      wire,
		closeOnce: closeOnce,
	}, nil
}

func mapSecondarySFTPConnectErr(ctx context.Context, err error, workerID int, retryableDial bool) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrHostKeyRejected) || errors.Is(err, ErrAuthFailed) || errors.Is(err, ErrEngineClosed) {
		return err
	}
	if workerID > 0 {
		return wrapRedactedErr(errConnLimitReached, "SFTP secondary SSH connection rejected", err)
	}
	if retryableDial {
		return newTransientTransferErr("SFTP SSH reconnect failed", err, 0)
	}
	return err
}

func mapSecondarySFTPSessionErr(ctx context.Context, op string, err error, workerID int, retryableDial bool) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if workerID > 0 {
		return wrapRedactedErr(errConnLimitReached, "SFTP secondary "+op+" rejected", err)
	}
	if retryableDial {
		return newTransientTransferErr("SFTP "+op, err, 0)
	}
	if errors.Is(err, ErrProtocol) {
		return err
	}
	return wrapRedactedErr(ErrProtocol, op, err)
}

func (e *SFTPEngine) dialSSH(
	ctx context.Context,
	snap *sftpConfigSnapshot,
	tgt *sftpTarget,
	authMethods []ssh.AuthMethod,
	timeout time.Duration,
	rawURI string,
) (*ssh.Client, func(), error) {
	if snap == nil || snap.hostKeyCallback == nil {
		return nil, nil, ErrEngineClosed
	}
	netConn, err := (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", tgt.hostPort)
	if err != nil {
		return nil, nil, wrapRedactedErr(ErrProtocol, "SFTP TCP dial "+redact.URL(rawURI), err)
	}
	closeNet := sync.OnceFunc(func() { _ = netConn.Close() })
	stopDial := context.AfterFunc(ctx, closeNet)

	if dl := effectiveDeadline(e.base.Clock.Now(), ctx, timeout); !dl.IsZero() {
		_ = netConn.SetDeadline(dl)
	}

	hostKeyCB := snap.hostKeyCallback
	var hostKeyFailed atomic.Bool
	sshCfg := &ssh.ClientConfig{
		User:    tgt.username,
		Auth:    authMethods,
		Timeout: timeout,
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if err := hostKeyCB(hostname, remote, key); err != nil {
				hostKeyFailed.Store(true)
				return err
			}
			return nil
		},
	}

	cc, chans, reqs, err := ssh.NewClientConn(netConn, tgt.hostPort, sshCfg)
	if err != nil {
		stopDial()
		closeNet()
		if hostKeyFailed.Load() {
			return nil, nil, wrapRedactedErr(ErrHostKeyRejected, "SSH host key rejected for "+redact.URL(rawURI), err)
		}
		return nil, nil, classifySSHConnectError(rawURI, err)
	}
	_ = netConn.SetDeadline(time.Time{})
	client := ssh.NewClient(cc, chans, reqs)
	return client, func() {
		stopDial()
		closeNet()
	}, nil
}

func classifySSHConnectError(rawURI string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "unable to authenticate") || strings.Contains(msg, "no supported methods remain") {
		return wrapRedactedErr(ErrAuthFailed, "SSH authentication failed for "+redact.URL(rawURI), err)
	}
	return wrapRedactedErr(ErrProtocol, "SSH handshake failed for "+redact.URL(rawURI), err)
}

func (e *SFTPEngine) buildSSHAuthMethods(snap *sftpConfigSnapshot, tgt *sftpTarget) ([]ssh.AuthMethod, error) {
	if snap == nil || e.life.closed.Load() {
		return nil, ErrEngineClosed
	}

	var methods []ssh.AuthMethod
	if snap.privateKey.IsValid() {
		signer, err := parseSSHSigner(snap.privateKey, snap.privateKeyPassphrase)
		if err != nil {
			return nil, wrapRedactedErr(ErrAuthFailed, "parse SFTP private key", err)
		}
		methods = append(methods, ssh.PublicKeys(signer))
	}

	passBox := snap.password
	if tgt.urlPassBox.IsValid() {
		passBox = tgt.urlPassBox
	}
	if pw, ok := passBox.Reveal(); ok {
		methods = append(methods, ssh.Password(pw))
	}
	return methods, nil
}

func parseSSHSigner(keyBox, phraseBox secret.Box) (ssh.Signer, error) {
	keyPlain, ok := keyBox.Reveal()
	if !ok {
		return nil, wrapRedactedErr(ErrAuthFailed, "SFTP private key unavailable", nil)
	}
	if phrasePlain, hasPhrase := phraseBox.Reveal(); hasPhrase {
		return ssh.ParsePrivateKeyWithPassphrase([]byte(keyPlain), []byte(phrasePlain))
	}
	return ssh.ParsePrivateKey([]byte(keyPlain))
}

func buildSFTPRemoteResource(remotePath string, attrs sftpFileAttrs) remoteResource {
	totalLen := task.UnknownLength
	if attrs.hasSize {
		totalLen = attrs.size
	}
	lastMod := ""
	if attrs.hasMTime && attrs.mtime > 0 {
		lastMod = strconv.FormatUint(uint64(attrs.mtime), 10)
	}
	return remoteResource{
		SuggestedName: extractUntrustedBase(remotePath),
		TotalLength:   totalLen,
		LastModified:  lastMod,
		AcceptRanges:  true,
	}
}

func (e *SFTPEngine) streamSFTP(
	ctx context.Context,
	snap *sftpConfigSnapshot,
	s *Session,
	wire *sftpWireClient,
	handle []byte,
	startOffset int64,
	expectedTotal int64,
) error {
	if snap == nil {
		return ErrEngineClosed
	}
	offset := startOffset
	chunkLen := uint32(snap.readChunkSize)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, eof, err := wire.readAt(handle, uint64(offset), chunkLen)
		if err != nil {
			return err
		}
		if eof || len(data) == 0 {
			break
		}
		nextOff, err := s.writeStreamChunk(ctx, offset, expectedTotal, data)
		if err != nil {
			return err
		}
		offset = nextOff
	}

	if expectedTotal >= 0 && offset < expectedTotal {
		return fmt.Errorf("%w: got %d of %d bytes", ErrTruncatedTransfer, offset, expectedTotal)
	}
	if expectedTotal < 0 {
		s.progMu.Lock()
		s.totalLength = offset
		s.progMu.Unlock()
	}
	return nil
}
