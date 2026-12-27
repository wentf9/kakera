package extproto

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/httpauth"
)

type FTPConfig struct {
	BaseConfig
	Username    string
	Password    secret.Box
	Netrc       *httpauth.NetrcStore
	TLSConfig   *tls.Config
	ExplicitTLS bool
	ImplicitTLS bool
}

//kakera:opaque
//kakera:failclosed
type FTPEngine struct {
	cfg   FTPConfig
	netrc *httpauth.NetrcStore
	life  engineLifecycle
	valid bool
}

var (
	_ ports.ProtocolEngine                   = (*FTPEngine)(nil)
	_ ports.GlobalDownloadLimiterAwareEngine = (*FTPEngine)(nil)
)

func NewFTPEngine(cfg FTPConfig) (*FTPEngine, error) {
	base, err := validateBaseConfig(cfg.BaseConfig)
	if err != nil {
		return nil, err
	}
	if hasControlChars(cfg.Username) {
		return nil, fmt.Errorf("%w: %w: FTP Username contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	norm := cfg
	norm.BaseConfig = base
	return &FTPEngine{cfg: norm, netrc: norm.Netrc, life: newEngineLifecycle(), valid: true}, nil
}

func (e *FTPEngine) IsValid() bool {
	return e != nil && e.valid && !e.life.closed.Load()
}

// SetNetrcStore 线程安全地热替换 FTP 引擎使用的 .netrc 凭证存储。
func (e *FTPEngine) SetNetrcStore(store *httpauth.NetrcStore) {
	if e == nil || !e.valid {
		return
	}
	e.life.credMu.Lock()
	if !e.life.closed.Load() {
		e.netrc = store
	}
	e.life.credMu.Unlock()
}

func (e *FTPEngine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	if !e.IsValid() {
		return ErrEngineClosed
	}
	e.life.setGlobalDownloadLimiter(lim)
	return nil
}

func (e *FTPEngine) Protocol() task.Protocol { return task.ProtocolFTP }

func (e *FTPEngine) CanHandle(uri string) bool {
	auth, rest, ok := splitAuthorityScheme(uri, "ftp://", "ftps://")
	return ok && auth != "" && len(rest) >= 1 && rest[0] == '/'
}

func (e *FTPEngine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	if err := e.checkUsable(); err != nil {
		return nil, err
	}
	return startSession(ctx, e.cfg.BaseConfig, task.ProtocolFTP, e.CanHandle, &e.life, t, opts, cb, e.runTransfer)
}

func (e *FTPEngine) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
	defer cancel()
	return e.CloseContext(ctx)
}

func (e *FTPEngine) CloseContext(ctx context.Context) error {
	if e == nil || !e.valid {
		return nil
	}
	err := e.life.closeAll(ctx)
	e.life.credMu.Lock()
	e.cfg.Password = secret.None()
	e.netrc = nil
	e.life.credMu.Unlock()
	return err
}

func (e *FTPEngine) checkUsable() error {
	if e == nil || !e.valid {
		return ErrInvalidEngine
	}
	if e.life.closed.Load() {
		return ErrEngineClosed
	}
	return nil
}

type ftpTarget struct {
	scheme        string
	hostPort      string
	serverName    string
	remotePath    string
	isExplicitDir bool
	implicitTLS   bool
	explicitTLS   bool
	username      string
	hasURLUser    bool
	urlPassBox    secret.Box
}

type ftpDialParams struct {
	tgt         *ftpTarget
	passBox     secret.Box
	tlsCfg      *tls.Config
	useDataTLS  bool
	dialTimeout time.Duration
	rawURI      string
}

func (e *FTPEngine) parseTarget(rawURI string) (*ftpTarget, error) {
	u, err := url.Parse(rawURI)
	if err != nil || u.Host == "" {
		return nil, wrapRedactedErr(ErrUnsupportedURI, "invalid FTP URI", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "ftp" && scheme != "ftps" {
		return nil, wrapRedactedErr(ErrUnsupportedURI, "unsupported scheme "+scheme, nil)
	}
	hostname := u.Hostname()
	port := u.Port()
	if port == "" {
		if scheme == "ftps" {
			port = "990"
		} else {
			port = "21"
		}
	}
	remotePath := u.Path
	if remotePath == "" || !strings.HasPrefix(remotePath, "/") {
		return nil, wrapRedactedErr(ErrUnsupportedURI, "FTP URI missing remote path", nil)
	}
	if hasControlChars(remotePath) {
		return nil, wrapRedactedErr(ErrUnsupportedURI, "FTP remote path contains control characters", nil)
	}

	implicitTLS := scheme == "ftps" && (port == "990" || e.cfg.ImplicitTLS)
	explicitTLS := (scheme == "ftps" && !implicitTLS) || e.cfg.ExplicitTLS

	tgt := &ftpTarget{
		scheme:        scheme,
		hostPort:      net.JoinHostPort(hostname, port),
		serverName:    hostname,
		remotePath:    remotePath,
		isExplicitDir: remotePath == "/" || strings.HasSuffix(remotePath, "/"),
		implicitTLS:   implicitTLS,
		explicitTLS:   explicitTLS,
	}
	if u.User != nil {
		tgt.hasURLUser = true
		tgt.username = u.User.Username()
		if pw, hasPW := u.User.Password(); hasPW {
			tgt.urlPassBox = secret.New(pw)
		}
		if hasControlChars(tgt.username) {
			return nil, wrapRedactedErr(ErrUnsupportedURI, "FTP username contains control characters", nil)
		}
	}
	return tgt, nil
}

func (e *FTPEngine) runTransfer(ctx context.Context, s *Session) error {
	rawURI := s.primaryURI()
	tgt, err := e.parseTarget(rawURI)
	if err != nil {
		return err
	}
	username, passBox, err := e.resolveCredentials(tgt)
	if err != nil {
		return err
	}
	tgt.username = username
	opts := s.currentOptions()
	params := ftpDialParams{
		tgt:         tgt,
		passBox:     passBox,
		tlsCfg:      e.buildTLSConfig(tgt.serverName, !opts.CheckCertificate),
		useDataTLS:  tgt.implicitTLS || tgt.explicitTLS,
		dialTimeout: connectTimeoutFor(opts),
		rawURI:      rawURI,
	}

	ctrl, err := e.connectFTPControl(ctx, params, 0, false)
	if err != nil {
		return err
	}
	initial := &ftpInitialControlHolder{ctrl: ctrl}
	defer initial.closeUnused()

	if tgt.isExplicitDir {
		return e.runFTPRecursive(ctx, s, initial, params)
	}

	sizeVal, hasSize, sizeErr := ctrl.trySize(tgt.remotePath)
	if sizeErr != nil {
		return sizeErr
	}
	if hasSize {
		return e.runFTPFixedSizeFile(ctx, s, initial, params, sizeVal)
	}

	isDir, cwdErr := ctrl.tryCmdCode("CWD "+tgt.remotePath, 250, "FTP CWD")
	if cwdErr != nil {
		return cwdErr
	}
	if isDir {
		return e.runFTPRecursive(ctx, s, initial, params)
	}

	// Single-file fallback for servers that do not support SIZE on regular files.
	acceptRanges, restErr := ctrl.probeRestSupport()
	if restErr != nil {
		return restErr
	}
	meta := remoteResource{
		SuggestedName: extractUntrustedBase(tgt.remotePath),
		TotalLength:   task.UnknownLength,
		AcceptRanges:  acceptRanges,
	}
	resumeOffset, alreadyComplete, err := s.prepareTransfer(ctx, meta)
	if err != nil {
		return err
	}
	if alreadyComplete {
		ctrl.quitBestEffort()
		return nil
	}
	return e.executeFTPDataTransfer(ctx, s, ctrl, params, meta, resumeOffset)
}

func (e *FTPEngine) connectFTPControl(
	ctx context.Context,
	params ftpDialParams,
	workerID int,
	retryableDial bool,
) (*ftpControl, error) {
	ctrl, err := e.dialFTPControl(ctx, params, workerID, retryableDial)
	if err != nil {
		return nil, err
	}
	if err := ctrl.authenticate(ctx, params.tgt.username, params.passBox, workerID, retryableDial); err != nil {
		_ = ctrl.close()
		return nil, err
	}
	if params.useDataTLS {
		if err := ctrl.expectSetupCmd(ctx, "PBSZ 0", 200, "FTPS PBSZ", workerID, retryableDial); err != nil {
			_ = ctrl.close()
			return nil, err
		}
		if err := ctrl.expectSetupCmd(ctx, "PROT P", 200, "FTPS PROT P", workerID, retryableDial); err != nil {
			_ = ctrl.close()
			return nil, err
		}
	}
	if err := ctrl.expectSetupCmd(ctx, "TYPE I", 200, "FTP TYPE I", workerID, retryableDial); err != nil {
		_ = ctrl.close()
		return nil, err
	}
	return ctrl, nil
}

func (e *FTPEngine) resolveCredentials(tgt *ftpTarget) (string, secret.Box, error) {
	e.life.credMu.RLock()
	defer e.life.credMu.RUnlock()
	if e.life.closed.Load() {
		return "", secret.None(), ErrEngineClosed
	}
	return resolveFTPCredentials(tgt.hasURLUser, tgt.username, tgt.urlPassBox, e.cfg.Username, e.cfg.Password, e.netrc, tgt.serverName)
}

func (e *FTPEngine) resolvePasswordBox(tgt *ftpTarget) (secret.Box, error) {
	_, passBox, err := e.resolveCredentials(tgt)
	return passBox, err
}

func (e *FTPEngine) buildTLSConfig(serverName string, skipVerify bool) *tls.Config {
	var cfg *tls.Config
	if e.cfg.TLSConfig != nil {
		cfg = e.cfg.TLSConfig.Clone()
	} else {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if cfg.ServerName == "" {
		cfg.ServerName = serverName
	}
	if skipVerify {
		cfg.InsecureSkipVerify = true
	}
	return cfg
}

func (e *FTPEngine) upgradeDataConnTLS(
	ctx context.Context,
	rawConn net.Conn,
	params ftpDialParams,
) (io.Reader, *tls.Conn, error) {
	if !params.useDataTLS {
		return rawConn, nil, nil
	}
	if dl := effectiveDeadline(e.cfg.Clock.Now(), ctx, params.dialTimeout); !dl.IsZero() {
		_ = rawConn.SetDeadline(dl)
	}
	tlsData := tls.Client(rawConn, params.tlsCfg)
	if err := tlsData.HandshakeContext(ctx); err != nil {
		return nil, nil, err
	}
	_ = rawConn.SetDeadline(time.Time{})
	return tlsData, tlsData, nil
}

func (e *FTPEngine) executeFTPDataTransfer(
	ctx context.Context,
	s *Session,
	ctrl *ftpControl,
	params ftpDialParams,
	meta remoteResource,
	resumeOffset int64,
) error {
	rawConn, closeRaw, stopData, err := dialFTPDataConn(ctx, ctrl, params.dialTimeout)
	if err != nil {
		if errors.Is(err, ErrProtocol) || errors.Is(err, errConnLimitReached) || isTransientTransferErr(err) {
			return err
		}
		return wrapRedactedErr(ErrProtocol, "FTP data dial", err)
	}
	defer closeRaw()
	defer stopData()

	startOffset := resumeOffset
	if startOffset > 0 {
		if ok, restErr := ctrl.tryRest(startOffset); restErr != nil {
			return restErr
		} else if !ok {
			if err := s.resetTransferToZero(ctx, meta); err != nil {
				return err
			}
			startOffset = 0
		}
	}
	if err := ctrl.sendRetr(params.tgt.remotePath); err != nil {
		return err
	}

	streamReader, tlsData, tlsErr := e.upgradeDataConnTLS(ctx, rawConn, params)
	if tlsErr != nil {
		return wrapRedactedErr(ErrProtocol, "FTPS data TLS handshake", tlsErr)
	}
	if _, err := s.streamFromReader(ctx, streamReader, startOffset, meta.TotalLength); err != nil {
		return err
	}
	if tlsData != nil {
		_ = tlsData.Close()
	}
	closeRaw()
	if ctx.Err() == nil {
		code, msg, err := ctrl.readResponse()
		if err != nil {
			return wrapRedactedErr(ErrProtocol, "FTP transfer completion reply", err)
		}
		if code != 226 && code != 250 {
			return wrapRedactedErr(ErrProtocol, fmt.Sprintf("FTP transfer incomplete (%d %s)", code, msg), nil)
		}
		ctrl.quitBestEffort()
	}
	return nil
}

type ftpControl struct {
	mu           sync.Mutex
	rawConn      net.Conn
	conn         net.Conn
	tp           *textproto.Reader
	clock        ports.Clock
	closeRawOnce func()
	stopCancel   func() bool
}

func (e *FTPEngine) dialFTPControl(
	ctx context.Context,
	params ftpDialParams,
	workerID int,
	retryableDial bool,
) (*ftpControl, error) {
	rawConn, err := (&net.Dialer{Timeout: params.dialTimeout}).DialContext(ctx, "tcp", params.tgt.hostPort)
	if err != nil {
		return nil, classifyFTPDialError(ctx, params.rawURI, err, workerID, retryableDial)
	}
	closeRaw := sync.OnceFunc(func() { _ = rawConn.Close() })
	stopCancel := context.AfterFunc(ctx, closeRaw)

	if dl := effectiveDeadline(e.cfg.Clock.Now(), ctx, params.dialTimeout); !dl.IsZero() {
		_ = rawConn.SetDeadline(dl)
	}

	activeConn := rawConn
	if params.tgt.implicitTLS {
		tlsConn := tls.Client(rawConn, params.tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			stopCancel()
			closeRaw()
			return nil, classifyFTPTLSError(ctx, "FTPS implicit TLS handshake "+redact.URL(params.rawURI), err, workerID, retryableDial)
		}
		activeConn = tlsConn
	}
	c := &ftpControl{
		rawConn:      rawConn,
		conn:         activeConn,
		tp:           textproto.NewReader(bufio.NewReader(activeConn)),
		clock:        e.cfg.Clock,
		closeRawOnce: closeRaw,
		stopCancel:   stopCancel,
	}
	code, msg, err := c.readResponse()
	if err != nil {
		_ = c.close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if workerID > 0 || retryableDial {
			return nil, newTransientTransferErr("FTP greeting "+redact.URL(params.rawURI), err, 0)
		}
		return nil, wrapRedactedErr(ErrProtocol, "FTP connect "+redact.URL(params.rawURI), err)
	}
	if code != 220 {
		_ = c.close()
		return nil, mapFTPCmdReject("FTP greeting", code, msg)
	}
	if params.tgt.explicitTLS {
		if err := c.upgradeExplicitTLS(ctx, params.tlsCfg, workerID, retryableDial); err != nil {
			_ = c.close()
			return nil, err
		}
	}
	_ = rawConn.SetDeadline(time.Time{})
	if err := ctx.Err(); err != nil {
		_ = c.close()
		return nil, err
	}
	return c, nil
}

func classifyFTPDialError(ctx context.Context, rawURI string, err error, workerID int, retryableDial bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if workerID > 0 {
		return wrapRedactedErr(errConnLimitReached, "FTP worker dial "+redact.URL(rawURI), err)
	}
	if retryableDial {
		return newTransientTransferErr("FTP reconnect "+redact.URL(rawURI), err, 0)
	}
	return wrapRedactedErr(ErrProtocol, "FTP connect "+redact.URL(rawURI), err)
}

func classifyFTPTLSError(ctx context.Context, label string, err error, workerID int, retryableDial bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if isFatalTLSError(err) {
		return wrapRedactedErr(ErrProtocol, label, err)
	}
	if workerID > 0 {
		return wrapRedactedErr(errConnLimitReached, label, err)
	}
	if retryableDial {
		return newTransientTransferErr(label, err, 0)
	}
	return wrapRedactedErr(ErrProtocol, label, err)
}

func (c *ftpControl) upgradeExplicitTLS(ctx context.Context, tlsCfg *tls.Config, workerID int, retryableDial bool) error {
	if err := c.expectSetupCmd(ctx, "AUTH TLS", 234, "AUTH TLS", workerID, retryableDial); err != nil {
		return err
	}
	c.mu.Lock()
	rawConn := c.conn
	c.mu.Unlock()
	tlsConn := tls.Client(rawConn, tlsCfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return classifyFTPTLSError(ctx, "FTPS explicit TLS handshake", err, workerID, retryableDial)
	}
	c.mu.Lock()
	c.conn = tlsConn
	c.tp = textproto.NewReader(bufio.NewReader(tlsConn))
	c.mu.Unlock()
	return nil
}

func (c *ftpControl) bindContext(ctx context.Context) func() bool {
	if c == nil || ctx == nil {
		return func() bool { return false }
	}
	c.mu.Lock()
	closeRaw := c.closeRawOnce
	c.mu.Unlock()
	if closeRaw == nil {
		return func() bool { return false }
	}
	return context.AfterFunc(ctx, closeRaw)
}

func (c *ftpControl) close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	stop := c.stopCancel
	c.stopCancel = nil
	closeRaw := c.closeRawOnce
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
	if closeRaw != nil {
		closeRaw()
	}
	return nil
}

func (c *ftpControl) readResponse() (int, string, error) {
	c.mu.Lock()
	tp := c.tp
	c.mu.Unlock()
	return tp.ReadResponse(0)
}

func (c *ftpControl) cmd(line string) (int, string, error) {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if err := writeAllConn(conn, []byte(line+"\r\n")); err != nil {
		return 0, "", err
	}
	return c.readResponse()
}

func (c *ftpControl) expectSetupCmd(ctx context.Context, line string, wantCode int, label string, workerID int, retryableDial bool) error {
	code, msg, err := c.cmd(line)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if workerID > 0 || retryableDial {
			return newTransientTransferErr(label+" failed", err, 0)
		}
		return wrapRedactedErr(ErrProtocol, label+" failed", err)
	}
	if code != wantCode {
		return mapFTPCmdReject(label, code, msg)
	}
	return nil
}

func (c *ftpControl) tryCmdCode(line string, wantCode int, label string) (bool, error) {
	code, msg, err := c.cmd(line)
	if err != nil {
		return false, wrapRedactedErr(ErrProtocol, label+" command failed", err)
	}
	if code == wantCode {
		return true, nil
	}
	if isFTPConnLimitReply(code, msg) {
		return false, mapFTPCmdReject(label, code, msg)
	}
	return false, nil
}

func (c *ftpControl) authenticate(ctx context.Context, username string, passBox secret.Box, workerID int, retryableDial bool) error {
	code, msg, err := c.cmd("USER " + username)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if workerID > 0 || retryableDial {
			return newTransientTransferErr("FTP USER command failed", err, 0)
		}
		return wrapRedactedErr(ErrProtocol, "FTP USER command failed", err)
	}
	if code == 230 {
		return nil
	}
	if code != 331 {
		return mapFTPAuthError(code, msg)
	}
	if !passBox.IsValid() {
		passBox = secret.New("anonymous@")
	}
	code, msg, err = c.sendPass(passBox)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if (workerID > 0 || retryableDial) && !errors.Is(err, ErrAuthFailed) && !errors.Is(err, ErrInvalidConfig) {
			return newTransientTransferErr("FTP PASS command failed", err, 0)
		}
		return err
	}
	if code != 230 && code != 202 {
		return mapFTPAuthError(code, msg)
	}
	return nil
}

func (c *ftpControl) sendPass(passBox secret.Box) (int, string, error) {
	pw, ok := passBox.Reveal()
	if !ok {
		return 0, "", wrapRedactedErr(ErrAuthFailed, "FTP password unavailable", nil)
	}
	if strings.ContainsAny(pw, "\r\n\x00") {
		return 0, "", wrapRedactedErr(ErrInvalidConfig, "FTP password contains control characters", nil)
	}
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()

	cmd := make([]byte, 5+len(pw)+2)
	copy(cmd, "PASS ")
	copy(cmd[5:], pw)
	cmd[5+len(pw)] = '\r'
	cmd[5+len(pw)+1] = '\n'
	if err := writeAllConn(conn, cmd); err != nil {
		return 0, "", err
	}
	return c.readResponse()
}

func (c *ftpControl) trySize(remotePath string) (size int64, ok bool, err error) {
	code, msg, err := c.cmd("SIZE " + remotePath)
	if err != nil {
		return 0, false, wrapRedactedErr(ErrProtocol, "FTP SIZE command failed", err)
	}
	if code == 213 {
		if sz, okParse := parseNonNegDecimal(strings.TrimSpace(msg)); okParse {
			return sz, true, nil
		}
	}
	if isFTPConnLimitReply(code, msg) {
		return 0, false, mapFTPCmdReject("FTP SIZE", code, msg)
	}
	return 0, false, nil
}

func (c *ftpControl) probeRestSupport() (bool, error) { return c.tryRest(0) }

func (c *ftpControl) tryRest(offset int64) (bool, error) {
	return c.tryCmdCode("REST "+strconv.FormatInt(offset, 10), 350, "FTP REST")
}

func (c *ftpControl) sendRetr(remotePath string) error {
	code, msg, err := c.cmd("RETR " + remotePath)
	if err != nil {
		return newTransientTransferErr("FTP RETR failed", err, 0)
	}
	switch code {
	case 125, 150:
		return nil
	case 421:
		return wrapRedactedErr(errConnLimitReached, fmt.Sprintf("FTP 421 %s", msg), nil)
	case 425, 426, 450, 451, 452:
		return newTransientTransferErr(fmt.Sprintf("FTP RETR transient (%d %s)", code, msg), nil, 0)
	case 550:
		return wrapRedactedErr(ErrRemoteNotFound, fmt.Sprintf("FTP 550 %s", msg), nil)
	case 530, 532:
		return wrapRedactedErr(ErrAuthFailed, fmt.Sprintf("FTP %d %s", code, msg), nil)
	default:
		return wrapRedactedErr(ErrProtocol, fmt.Sprintf("FTP RETR rejected (%d %s)", code, msg), nil)
	}
}

func (c *ftpControl) openPassiveAddr() (string, error) {
	c.mu.Lock()
	remoteHost, _, hostErr := net.SplitHostPort(c.rawConn.RemoteAddr().String())
	c.mu.Unlock()
	if hostErr != nil || remoteHost == "" {
		return "", wrapRedactedErr(ErrProtocol, "unable to determine FTP server host", hostErr)
	}

	code, msg, err := c.cmd("EPSV")
	if err != nil {
		return "", newTransientTransferErr("FTP EPSV failed", err, 0)
	}
	if code == 229 {
		if port, pErr := parseEPSVPort(msg); pErr == nil {
			return net.JoinHostPort(remoteHost, strconv.Itoa(port)), nil
		}
	}
	if isFTPConnLimitReply(code, msg) {
		return "", mapFTPCmdReject("FTP EPSV", code, msg)
	}

	code, msg, err = c.cmd("PASV")
	if err != nil {
		return "", newTransientTransferErr("FTP PASV failed", err, 0)
	}
	if code != 227 {
		return "", mapFTPCmdReject("FTP PASV", code, msg)
	}
	port, err := parsePASVPort(msg)
	if err != nil {
		return "", wrapRedactedErr(ErrProtocol, "invalid FTP PASV response", err)
	}
	return net.JoinHostPort(remoteHost, strconv.Itoa(port)), nil
}

func (c *ftpControl) quitBestEffort() {
	if c == nil {
		return
	}
	c.mu.Lock()
	raw := c.rawConn
	clk := c.clock
	c.mu.Unlock()
	if raw != nil && clk != nil {
		_ = raw.SetDeadline(clk.Now().Add(time.Second))
	}
	_, _, _ = c.cmd("QUIT")
}

func isFTPConnLimitReply(code int, msg string) bool {
	if code == 421 {
		return true
	}
	if code == 530 {
		lower := strings.ToLower(msg)
		return strings.Contains(lower, "too many") ||
			strings.Contains(lower, "max connection") ||
			strings.Contains(lower, "maximum number") ||
			strings.Contains(lower, "connection limit")
	}
	return false
}

func mapFTPCmdReject(op string, code int, msg string) error {
	if isFTPConnLimitReply(code, msg) {
		return wrapRedactedErr(errConnLimitReached, fmt.Sprintf("%s rejected (%d %s)", op, code, msg), nil)
	}
	return wrapRedactedErr(ErrProtocol, fmt.Sprintf("%s rejected (%d %s)", op, code, msg), nil)
}

func mapFTPAuthError(code int, msg string) error {
	if isFTPConnLimitReply(code, msg) {
		return wrapRedactedErr(errConnLimitReached, fmt.Sprintf("FTP %d %s", code, msg), nil)
	}
	if code == 530 || code == 430 || code == 532 {
		return wrapRedactedErr(ErrAuthFailed, fmt.Sprintf("FTP %d %s", code, msg), nil)
	}
	return wrapRedactedErr(ErrProtocol, fmt.Sprintf("FTP login rejected (%d %s)", code, msg), nil)
}

func parseEPSVPort(msg string) (int, error) {
	start := strings.IndexByte(msg, '(')
	end := strings.LastIndexByte(msg, ')')
	if start < 0 || end <= start+4 {
		return 0, fmt.Errorf("malformed EPSV reply")
	}
	inner := msg[start+1 : end]
	parts := strings.Split(inner, string(inner[0]))
	if len(parts) < 5 {
		return 0, fmt.Errorf("malformed EPSV fields")
	}
	port, ok := parseNonNegDecimal(parts[3])
	if !ok || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid EPSV port")
	}
	return int(port), nil
}

func parsePASVPort(msg string) (int, error) {
	start := strings.IndexByte(msg, '(')
	end := strings.LastIndexByte(msg, ')')
	if start < 0 || end <= start {
		return 0, fmt.Errorf("malformed PASV reply")
	}
	parts := strings.Split(msg[start+1:end], ",")
	if len(parts) != 6 {
		return 0, fmt.Errorf("malformed PASV tuple")
	}
	p1, ok1 := parseNonNegDecimal(strings.TrimSpace(parts[4]))
	p2, ok2 := parseNonNegDecimal(strings.TrimSpace(parts[5]))
	if !ok1 || !ok2 || p1 > 255 || p2 > 255 {
		return 0, fmt.Errorf("invalid PASV port octets")
	}
	port := int(p1*256 + p2)
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("PASV port out of range")
	}
	return port, nil
}

// writeAllConn takes net.Conn rather than io.Writer so kakeravet/secretguard recognizes the calibrated transport sink for PASS.
func writeAllConn(conn net.Conn, data []byte) error {
	for len(data) > 0 {
		n, err := conn.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return fmt.Errorf("short write to network connection")
		}
		data = data[n:]
	}
	return nil
}
