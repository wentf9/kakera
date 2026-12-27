package extproto

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

// --- Self-contained extended FTP/FTPS test server ---

type extFTPEntry struct {
	name      string
	isDir     bool
	isSymlink bool
	isSpecial bool
	data      []byte
	listStyle string // "unix", "unix-iso", "dos"
	omitSize  bool
}

type extFTPServer struct {
	ln          net.Listener
	nursery     *conc.Nursery
	user        string
	pass        string
	tlsCfg      *tls.Config
	implicitTLS bool

	dirs                     map[string][]extFTPEntry
	files                    map[string][]byte
	disableMLSD              atomic.Bool
	rejectREST               atomic.Bool
	rejectRestProbe          atomic.Bool
	maxActiveConns           atomic.Int32
	slowDelay                atomic.Int64
	oversendExtraBytes       atomic.Int32
	dropMidTransfer          atomic.Bool
	dropReconnectAuthTLSOnce atomic.Bool
	dropReconnectProtOnce    atomic.Bool
	dropReconnectTypeOnce    atomic.Bool

	activeConns       atomic.Int32
	peakActiveConns   atomic.Int32
	totalControlConns atomic.Int32
	totalRetrCount    atomic.Int32
	mlsdCount         atomic.Int32
	listCount         atomic.Int32
	sizeCount         atomic.Int32

	mu          sync.Mutex
	conns       map[net.Conn]struct{}
	restOffsets []int64
}

func startExtFTPServer(t *testing.T, user, pass string, dirs map[string][]extFTPEntry, tlsCfg *tls.Config, implicitTLS bool) *extFTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(ext-ftp): %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("NewNursery(ext-ftp): %v", err)
	}
	files := make(map[string][]byte)
	for dir, list := range dirs {
		normDir := normalizeFTPDirPath(dir)
		for _, item := range list {
			if !item.isDir && !item.isSymlink && !item.isSpecial {
				files[joinFTPPath(normDir, item.name)] = item.data
			}
		}
	}
	srv := &extFTPServer{
		ln:          ln,
		nursery:     nursery,
		user:        user,
		pass:        pass,
		tlsCfg:      tlsCfg,
		implicitTLS: implicitTLS,
		dirs:        dirs,
		files:       files,
		conns:       make(map[net.Conn]struct{}),
	}
	if err := nursery.Go(srv.acceptLoop); err != nil {
		_ = ln.Close()
		_ = nursery.Close()
		t.Fatalf("nursery.Go(ext-ftp): %v", err)
	}
	return srv
}

func (s *extFTPServer) Addr() string { return s.ln.Addr().String() }

func (s *extFTPServer) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	_ = s.nursery.Close()
}

func (s *extFTPServer) RestOffsets() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.restOffsets)
}

func (s *extFTPServer) acceptLoop(ctx context.Context) error {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return nil
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		c := conn
		_ = s.nursery.Go(func(gCtx context.Context) error {
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.serveConn(gCtx, c)
			return nil
		})
	}
}

func (s *extFTPServer) serveConn(ctx context.Context, conn net.Conn) {
	cur := s.activeConns.Add(1)
	defer s.activeConns.Add(-1)

	if maxCap := s.maxActiveConns.Load(); maxCap > 0 && cur > maxCap {
		_, _ = io.WriteString(conn, "421 Too many connections from this IP\r\n")
		return
	}
	connNum := s.totalControlConns.Add(1)
	for {
		peak := s.peakActiveConns.Load()
		if cur <= peak || s.peakActiveConns.CompareAndSwap(peak, cur) {
			break
		}
	}

	if s.implicitTLS && s.tlsCfg != nil {
		tc := tls.Server(conn, s.tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			return
		}
		conn = tc
	}

	sess := &extFTPSession{
		srv:     s,
		conn:    conn,
		reader:  bufio.NewReader(conn),
		cwd:     "/",
		connNum: connNum,
	}
	defer sess.closeDataLn()
	sess.reply("220 ext-ftp ready")

	for {
		line, err := sess.reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arg, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(strings.TrimSpace(verb))
		if err := sess.dispatch(ctx, verb, arg); err != nil {
			return
		}
	}
}

type extFTPSession struct {
	srv     *extFTPServer
	conn    net.Conn
	reader  *bufio.Reader
	authed  bool
	gotUser string
	cwd     string
	restOff int64
	protP   bool
	connNum int32
	dataLn  net.Listener
}

func (ms *extFTPSession) reply(msg string) {
	_, _ = io.WriteString(ms.conn, msg+"\r\n")
}

func (ms *extFTPSession) closeDataLn() {
	if ms.dataLn != nil {
		_ = ms.dataLn.Close()
		ms.dataLn = nil
	}
}

func (ms *extFTPSession) dispatch(ctx context.Context, verb, arg string) error {
	switch verb {
	case "AUTH":
		return ms.handleAuth(ctx, arg)
	case "USER":
		ms.gotUser = arg
		ms.reply("331 Password required")
	case "PASS":
		ms.handlePass(arg)
	case "PBSZ":
		ms.reply("200 PBSZ=0")
	case "PROT":
		if ms.connNum >= 2 && ms.srv.dropReconnectProtOnce.Swap(false) {
			return io.EOF
		}
		ms.protP = strings.EqualFold(arg, "P")
		ms.reply("200 PROT set")
	case "TYPE":
		if ms.connNum >= 2 && ms.srv.dropReconnectTypeOnce.Swap(false) {
			return io.EOF
		}
		ms.reply("200 Binary mode")
	case "CWD":
		ms.handleCWD(arg)
	case "SIZE":
		ms.handleSize(arg)
	case "REST":
		ms.handleRest(arg)
	case "EPSV":
		ms.handleEPSV()
	case "MLSD":
		return ms.handleMLSD(ctx)
	case "LIST":
		ms.srv.listCount.Add(1)
		return ms.sendListing(ctx, false)
	case "RETR":
		return ms.handleRetr(ctx, arg)
	case "QUIT":
		ms.reply("221 Goodbye")
		return io.EOF
	default:
		ms.reply("502 Not implemented")
	}
	return nil
}

func (ms *extFTPSession) handleAuth(ctx context.Context, arg string) error {
	if !strings.EqualFold(arg, "TLS") || ms.srv.tlsCfg == nil {
		ms.reply("502 AUTH unsupported")
		return nil
	}
	if ms.connNum >= 2 && ms.srv.dropReconnectAuthTLSOnce.Swap(false) {
		ms.reply("234 Proceed with TLS")
		return io.EOF
	}
	ms.reply("234 Proceed with TLS")
	tc := tls.Server(ms.conn, ms.srv.tlsCfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		return err
	}
	ms.conn = tc
	ms.reader = bufio.NewReader(tc)
	return nil
}

func (ms *extFTPSession) handlePass(arg string) {
	if ms.gotUser == ms.srv.user && arg == ms.srv.pass {
		ms.authed = true
		ms.reply("230 Login successful")
		return
	}
	ms.reply("530 Login incorrect")
}

func (ms *extFTPSession) handleCWD(arg string) {
	norm := normalizeFTPDirPath(arg)
	if _, ok := ms.srv.dirs[norm]; ok {
		ms.cwd = norm
		ms.reply("250 Directory changed")
		return
	}
	ms.reply("550 Not a directory")
}

func (ms *extFTPSession) handleSize(arg string) {
	ms.srv.sizeCount.Add(1)
	if data, ok := ms.srv.files[arg]; ok {
		ms.reply(fmt.Sprintf("213 %d", len(data)))
		return
	}
	ms.reply("550 File not found")
}

func (ms *extFTPSession) handleRest(arg string) {
	off, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
	if err != nil || off < 0 {
		ms.reply("501 Invalid REST")
		return
	}
	if (off == 0 && ms.srv.rejectRestProbe.Load()) || (off > 0 && ms.srv.rejectREST.Load()) {
		ms.reply("502 REST not supported")
		return
	}
	ms.restOff = off
	ms.srv.mu.Lock()
	ms.srv.restOffsets = append(ms.srv.restOffsets, off)
	ms.srv.mu.Unlock()
	ms.reply("350 Restart position accepted")
}

func (ms *extFTPSession) handleEPSV() {
	ms.closeDataLn()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		ms.reply("425 EPSV failed")
		return
	}
	ms.dataLn = ln
	port := ln.Addr().(*net.TCPAddr).Port
	ms.reply(fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|)", port))
}

func (ms *extFTPSession) handleMLSD(ctx context.Context) error {
	ms.srv.mlsdCount.Add(1)
	if ms.srv.disableMLSD.Load() {
		ms.reply("502 MLSD not implemented")
		return nil
	}
	return ms.sendListing(ctx, true)
}

func (ms *extFTPSession) acceptDataConn(ctx context.Context) (net.Conn, error) {
	if ms.dataLn == nil {
		return nil, errors.New("no passive listener")
	}
	dc, err := ms.dataLn.Accept()
	ms.closeDataLn()
	if err != nil {
		return nil, err
	}
	if ms.protP && ms.srv.tlsCfg != nil {
		tc := tls.Server(dc, ms.srv.tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = dc.Close()
			return nil, err
		}
		return tc, nil
	}
	return dc, nil
}

func (ms *extFTPSession) sendListing(ctx context.Context, mlsd bool) error {
	items, ok := ms.srv.dirs[ms.cwd]
	if !ok {
		ms.reply("550 Directory not found")
		ms.closeDataLn()
		return nil
	}
	ms.reply("150 Opening directory data connection")
	dc, err := ms.acceptDataConn(ctx)
	if err != nil {
		ms.reply("425 Accept failed")
		return nil
	}
	body := formatExtFTPList(items)
	if mlsd {
		body = formatExtFTPMLSD(items)
	}
	_, _ = io.WriteString(dc, body)
	_ = dc.Close()
	ms.reply("226 Directory send OK")
	return nil
}

func formatExtFTPMLSD(items []extFTPEntry) string {
	var b strings.Builder
	b.WriteString("type=cdir; .\r\n")
	b.WriteString("type=pdir; ..\r\n")
	for _, it := range items {
		switch {
		case it.isSymlink:
			fmt.Fprintf(&b, "type=OS.unix=slink:/etc/passwd;modify=20251021072800; %s\r\n", it.name)
		case it.isSpecial:
			fmt.Fprintf(&b, "type=OS.unix=chr-1/3; %s\r\n", it.name)
		case it.isDir:
			fmt.Fprintf(&b, "type=dir;modify=20251021072800; %s\r\n", it.name)
		case it.omitSize:
			fmt.Fprintf(&b, "type=file;modify=20251021072800; %s\r\n", it.name)
		default:
			fmt.Fprintf(&b, "type=file;size=%d;modify=20251021072800; %s\r\n", len(it.data), it.name)
		}
	}
	return b.String()
}

func formatExtFTPList(items []extFTPEntry) string {
	var b strings.Builder
	b.WriteString("total 42\r\n")
	b.WriteString("drwxr-xr-x 2 root root 4096 Oct 21 07:28 .\r\n")
	b.WriteString("drwxr-xr-x 2 root root 4096 Oct 21 07:28 ..\r\n")
	for _, it := range items {
		b.WriteString(formatOneExtFTPListLine(it))
	}
	return b.String()
}

func formatOneExtFTPListLine(it extFTPEntry) string {
	if it.isSymlink {
		return fmt.Sprintf("lrwxrwxrwx 1 root root 11 Oct 21 07:28 %s -> /etc/passwd\r\n", it.name)
	}
	if it.isSpecial {
		return fmt.Sprintf("crw-rw-rw- 1 root root 1, 3 Oct 21 07:28 %s\r\n", it.name)
	}
	switch it.listStyle {
	case "dos":
		if it.isDir {
			return fmt.Sprintf("10-21-25  07:28AM       <DIR>          %s\r\n", it.name)
		}
		return fmt.Sprintf("10-21-25  07:28AM       %14d %s\r\n", len(it.data), it.name)
	case "unix-iso":
		if it.isDir {
			return fmt.Sprintf("drwxr-xr-x 2 user group 4096 2025-10-21 07:28 %s\r\n", it.name)
		}
		return fmt.Sprintf("-rw-r--r-- 1 user group %d 2025-10-21 07:28 %s\r\n", len(it.data), it.name)
	default:
		if it.isDir {
			return fmt.Sprintf("drwxr-xr-x 2 user group 4096 Oct 21 07:28 %s\r\n", it.name)
		}
		return fmt.Sprintf("-rw-r--r-- 1 user group %d Oct 21 07:28 %s\r\n", len(it.data), it.name)
	}
}

func (ms *extFTPSession) handleRetr(ctx context.Context, arg string) error {
	payload, ok := ms.srv.files[arg]
	if !ok {
		ms.reply("550 File not found")
		ms.closeDataLn()
		return nil
	}
	ms.srv.totalRetrCount.Add(1)
	ms.reply("150 Opening BINARY data connection")
	dc, err := ms.acceptDataConn(ctx)
	if err != nil {
		ms.reply("425 Accept failed")
		return nil
	}
	send := payload
	if ms.restOff > 0 && ms.restOff <= int64(len(payload)) {
		send = payload[ms.restOff:]
	}
	ms.restOff = 0

	if ms.srv.dropMidTransfer.Swap(false) && len(send) > 8192 {
		_, _ = dc.Write(send[:8192])
		_ = dc.Close()
		ms.reply("426 Connection closed; transfer aborted")
		return nil
	}
	if extraN := int(ms.srv.oversendExtraBytes.Load()); extraN > 0 {
		extra := bytes.Repeat([]byte("Z"), extraN)
		send = append(slices.Clone(send), extra...)
	}
	writePayloadSlowOrFast(ctx, dc, send, time.Duration(ms.srv.slowDelay.Load()))
	_ = dc.Close()
	ms.reply("226 Transfer complete")
	return nil
}

// --- Self-contained extended SFTP v3 test server ---

type extSFTPNode struct {
	mode uint32
	data []byte
}

type extSFTPServer struct {
	ln                      net.Listener
	nursery                 *conc.Nursery
	hostSigner              ssh.Signer
	serverCfg               *ssh.ServerConfig
	nodes                   map[string]extSFTPNode
	children                map[string][]string
	maxReadBytes            atomic.Uint32
	readdirBatchSize        atomic.Int32
	omitReadDirAttrs        atomic.Bool
	rejectOpenOnDir         atomic.Bool
	maxActiveConns          atomic.Int32
	slowReadDelay           atomic.Int64
	dropConnOnce            atomic.Bool
	duplicateReadDirEntries atomic.Bool

	activeConns     atomic.Int32
	peakActiveConns atomic.Int32
	totalSSHConns   atomic.Int32
	totalOpenCount  atomic.Int32
	lstatCount      atomic.Int32
	statCount       atomic.Int32
	opendirCount    atomic.Int32

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func startExtSFTPServer(t *testing.T, user, pass string, nodes map[string]extSFTPNode) *extSFTPServer {
	t.Helper()
	hostSigner, _ := generateTestSSHKey(t)
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == user && string(pw) == pass {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("bad credentials")
		},
	}
	cfg.AddHostKey(hostSigner)

	children := make(map[string][]string)
	for p := range nodes {
		if p == "/" {
			continue
		}
		dir := path.Dir(p)
		base := path.Base(p)
		children[dir] = append(children[dir], base)
	}
	for dir := range children {
		sort.Strings(children[dir])
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(ext-sftp): %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("NewNursery(ext-sftp): %v", err)
	}
	srv := &extSFTPServer{
		ln:         ln,
		nursery:    nursery,
		hostSigner: hostSigner,
		serverCfg:  cfg,
		nodes:      nodes,
		children:   children,
		conns:      make(map[net.Conn]struct{}),
	}
	srv.readdirBatchSize.Store(4)
	if err := nursery.Go(srv.acceptLoop); err != nil {
		_ = ln.Close()
		_ = nursery.Close()
		t.Fatalf("nursery.Go(ext-sftp): %v", err)
	}
	return srv
}

func (s *extSFTPServer) Addr() string           { return s.ln.Addr().String() }
func (s *extSFTPServer) HostKey() ssh.PublicKey { return s.hostSigner.PublicKey() }

func (s *extSFTPServer) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	_ = s.nursery.Close()
}

func (s *extSFTPServer) acceptLoop(ctx context.Context) error {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return nil
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		c := conn
		_ = s.nursery.Go(func(gCtx context.Context) error {
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.serveSSHConn(gCtx, c)
			return nil
		})
	}
}

func (s *extSFTPServer) serveSSHConn(ctx context.Context, conn net.Conn) {
	cur := s.activeConns.Add(1)
	defer s.activeConns.Add(-1)
	if maxCap := s.maxActiveConns.Load(); maxCap > 0 && cur > maxCap {
		// Simulate SSH MaxStartups drop before completing handshake.
		return
	}
	s.totalSSHConns.Add(1)
	for {
		peak := s.peakActiveConns.Load()
		if cur <= peak || s.peakActiveConns.CompareAndSwap(peak, cur) {
			break
		}
	}

	sc, chans, reqs, err := ssh.NewServerConn(conn, s.serverCfg)
	if err != nil {
		return
	}
	defer func() { _ = sc.Close() }()

	_ = s.nursery.Go(func(context.Context) error {
		ssh.DiscardRequests(reqs)
		return nil
	})
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "only session supported")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			continue
		}
		channel := ch
		requests := chReqs
		_ = s.nursery.Go(func(gCtx context.Context) error {
			defer func() { _ = channel.Close() }()
			s.serveSFTPChannel(gCtx, channel, requests)
			return nil
		})
	}
}

type extSFTPHandle struct {
	path      string
	isDir     bool
	node      extSFTPNode
	dirNames  []string
	dirCursor int
}

func (s *extSFTPServer) serveSFTPChannel(ctx context.Context, ch ssh.Channel, reqs <-chan *ssh.Request) {
	started := make(chan struct{}, 1)
	_ = s.nursery.Go(func(context.Context) error {
		for req := range reqs {
			if req.Type == "subsystem" && len(req.Payload) >= 4 {
				n := binary.BigEndian.Uint32(req.Payload[:4])
				if int(4+n) <= len(req.Payload) && string(req.Payload[4:4+n]) == "sftp" {
					_ = req.Reply(true, nil)
					select {
					case started <- struct{}{}:
					default:
					}
					continue
				}
			}
			_ = req.Reply(false, nil)
		}
		return nil
	})
	select {
	case <-started:
	case <-ctx.Done():
		return
	}

	handles := make(map[string]*extSFTPHandle)
	nextHID := 0
	for {
		pktType, body, err := readSFTPPacketFrom(ch)
		if err != nil {
			return
		}
		if err := s.handlePacket(ctx, ch, pktType, body, handles, &nextHID); err != nil {
			return
		}
	}
}

func encodeExtSFTPAttrs(node extSFTPNode, omit bool) []byte {
	var p []byte
	if omit {
		return binary.BigEndian.AppendUint32(p, 0)
	}
	flags := uint32(sshFilexferAttrSize | sshFilexferAttrPerms | sshFilexferAttrACModTime)
	p = binary.BigEndian.AppendUint32(p, flags)
	p = binary.BigEndian.AppendUint64(p, uint64(len(node.data)))
	p = binary.BigEndian.AppendUint32(p, node.mode)
	p = binary.BigEndian.AppendUint32(p, 1700000000)
	p = binary.BigEndian.AppendUint32(p, 1700000005)
	return p
}

func (s *extSFTPServer) handlePacket(
	ctx context.Context,
	ch ssh.Channel,
	pktType byte,
	body []byte,
	handles map[string]*extSFTPHandle,
	nextHID *int,
) error {
	switch pktType {
	case sshFXPInit:
		var p [4]byte
		binary.BigEndian.PutUint32(p[:], sftpVersion3)
		return writeSFTPPacketTo(ch, sshFXPVersion, p[:])
	case sshFXPOpen:
		return s.handleOpen(ch, body, handles, nextHID)
	case sshFXPFstat:
		return s.handleFstat(ch, body, handles)
	case sshFXPLstat:
		s.lstatCount.Add(1)
		return s.handlePathStat(ch, body)
	case sshFXPStat:
		s.statCount.Add(1)
		return s.handlePathStat(ch, body)
	case sshFXPOpendir:
		s.opendirCount.Add(1)
		return s.handleOpendir(ch, body, handles, nextHID)
	case sshFXPReaddir:
		return s.handleReaddir(ch, body, handles)
	case sshFXPRead:
		return s.handleRead(ctx, ch, body, handles)
	case sshFXPClose:
		return s.handleClose(ch, body, handles)
	default:
		reqID, _, _ := readUint32(body)
		return writeSFTPStatusTo(ch, reqID, sshFXOpUnsupported, "unsupported")
	}
}

func (s *extSFTPServer) handleOpen(ch ssh.Channel, body []byte, handles map[string]*extSFTPHandle, nextHID *int) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	rawPath, _, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	p := normalizeSFTPDirPath(string(rawPath))
	node, ok := s.nodes[p]
	if !ok {
		return writeSFTPStatusTo(ch, reqID, sshFXNoSuchFile, "no such file")
	}
	if (node.mode&sftpModeTypeMask) == sftpModeDir && s.rejectOpenOnDir.Load() {
		return writeSFTPStatusTo(ch, reqID, sshFXFailure, "is a directory")
	}
	if (node.mode & sftpModeTypeMask) == sftpModeReg {
		s.totalOpenCount.Add(1)
	}
	*nextHID++
	hid := "f" + strconv.Itoa(*nextHID)
	handles[hid] = &extSFTPHandle{path: p, isDir: (node.mode & sftpModeTypeMask) == sftpModeDir, node: node}
	var out []byte
	out = binary.BigEndian.AppendUint32(out, reqID)
	out = appendSFTPString(out, []byte(hid))
	return writeSFTPPacketTo(ch, sshFXPHandle, out)
}

func (s *extSFTPServer) handleFstat(ch ssh.Channel, body []byte, handles map[string]*extSFTPHandle) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	hid, _, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	h, ok := handles[string(hid)]
	if !ok {
		return writeSFTPStatusTo(ch, reqID, sshFXNoSuchFile, "bad handle")
	}
	var out []byte
	out = binary.BigEndian.AppendUint32(out, reqID)
	out = append(out, encodeExtSFTPAttrs(h.node, false)...)
	return writeSFTPPacketTo(ch, sshFXPAttrs, out)
}

func (s *extSFTPServer) handlePathStat(ch ssh.Channel, body []byte) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	rawPath, _, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	node, ok := s.nodes[normalizeSFTPDirPath(string(rawPath))]
	if !ok {
		return writeSFTPStatusTo(ch, reqID, sshFXNoSuchFile, "no such file")
	}
	var out []byte
	out = binary.BigEndian.AppendUint32(out, reqID)
	out = append(out, encodeExtSFTPAttrs(node, false)...)
	return writeSFTPPacketTo(ch, sshFXPAttrs, out)
}

func (s *extSFTPServer) handleOpendir(ch ssh.Channel, body []byte, handles map[string]*extSFTPHandle, nextHID *int) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	rawPath, _, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	p := normalizeSFTPDirPath(string(rawPath))
	node, ok := s.nodes[p]
	if !ok {
		return writeSFTPStatusTo(ch, reqID, sshFXNoSuchFile, "no such dir")
	}
	if (node.mode & sftpModeTypeMask) != sftpModeDir {
		return writeSFTPStatusTo(ch, reqID, sshFXFailure, "not a directory")
	}
	*nextHID++
	hid := "d" + strconv.Itoa(*nextHID)
	names := append([]string{".", ".."}, s.children[p]...)
	if s.duplicateReadDirEntries.Load() {
		names = append(names, s.children[p]...)
	}
	handles[hid] = &extSFTPHandle{path: p, isDir: true, node: node, dirNames: names}
	var out []byte
	out = binary.BigEndian.AppendUint32(out, reqID)
	out = appendSFTPString(out, []byte(hid))
	return writeSFTPPacketTo(ch, sshFXPHandle, out)
}

func (s *extSFTPServer) handleReaddir(ch ssh.Channel, body []byte, handles map[string]*extSFTPHandle) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	hid, _, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	h, ok := handles[string(hid)]
	if !ok || !h.isDir {
		return writeSFTPStatusTo(ch, reqID, sshFXFailure, "bad dir handle")
	}
	if h.dirCursor >= len(h.dirNames) {
		return writeSFTPStatusTo(ch, reqID, sshFXEOF, "EOF")
	}
	batchSize := max(int(s.readdirBatchSize.Load()), 1)
	end := min(h.dirCursor+batchSize, len(h.dirNames))
	batch := h.dirNames[h.dirCursor:end]
	h.dirCursor = end

	omitAttrs := s.omitReadDirAttrs.Load()
	var out []byte
	out = binary.BigEndian.AppendUint32(out, reqID)
	out = binary.BigEndian.AppendUint32(out, uint32(len(batch)))
	for _, name := range batch {
		out = appendSFTPString(out, []byte(name))
		out = appendSFTPString(out, []byte(name))
		if name == "." || name == ".." {
			out = append(out, encodeExtSFTPAttrs(extSFTPNode{mode: sftpModeDir | 0o755}, omitAttrs)...)
			continue
		}
		node := s.nodes[joinSFTPPath(h.path, name)]
		out = append(out, encodeExtSFTPAttrs(node, omitAttrs)...)
	}
	return writeSFTPPacketTo(ch, sshFXPName, out)
}

func (s *extSFTPServer) handleRead(ctx context.Context, ch ssh.Channel, body []byte, handles map[string]*extSFTPHandle) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	hid, rest, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	off, rest, err := readUint64(rest)
	if err != nil {
		return err
	}
	length, _, err := readUint32(rest)
	if err != nil {
		return err
	}
	h, ok := handles[string(hid)]
	if !ok {
		return writeSFTPStatusTo(ch, reqID, sshFXNoSuchFile, "bad handle")
	}
	if s.dropConnOnce.Swap(false) && off > 0 {
		return io.EOF
	}
	if delay := time.Duration(s.slowReadDelay.Load()); delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	data := h.node.data
	if off >= uint64(len(data)) {
		return writeSFTPStatusTo(ch, reqID, sshFXEOF, "EOF")
	}
	reqLen := uint64(length)
	if maxR := s.maxReadBytes.Load(); maxR > 0 && reqLen > uint64(maxR) {
		reqLen = uint64(maxR)
	}
	end := min(off+reqLen, uint64(len(data)))
	var out []byte
	out = binary.BigEndian.AppendUint32(out, reqID)
	out = appendSFTPString(out, data[off:end])
	return writeSFTPPacketTo(ch, sshFXPData, out)
}

func (s *extSFTPServer) handleClose(ch ssh.Channel, body []byte, handles map[string]*extSFTPHandle) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	hid, _, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	delete(handles, string(hid))
	return writeSFTPStatusTo(ch, reqID, sshFXOK, "ok")
}

// --- Shared test helpers ---

func multiConnTestOpts(t *testing.T, workers int, minSplitBytes int64) option.EffectiveTaskOptions {
	t.Helper()
	ms, err := option.NewByteSize(minSplitBytes)
	if err != nil {
		t.Fatalf("option.NewByteSize(%d): %v", minSplitBytes, err)
	}
	opts := defaultTestOpts()
	opts.Split = workers
	opts.MaxConnectionPerServer = workers
	opts.MinSplitSize = ms
	opts.MaxTries = 5
	opts.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)
	return opts
}

func seedNonContiguousFile(
	t *testing.T,
	fs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	relPath pathalg.LocalRootedDest,
	payload []byte,
	ranges []interval.Range,
) task.TaskProgress {
	t.Helper()
	partDest, err := relPath.WithSuffix(DefaultPartSuffix)
	if err != nil {
		t.Fatalf("WithSuffix: %v", err)
	}
	if err := fs.EnsureRoot(dir, defaultDirPerm); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	raf, err := fs.OpenRandomAccess(dir, partDest, 0o644)
	if err != nil {
		t.Fatalf("OpenRandomAccess: %v", err)
	}
	for _, r := range ranges {
		if _, err := raf.WriteAt(payload[r.Start:r.End], r.Start); err != nil {
			_ = raf.Close()
			t.Fatalf("WriteAt: %v", err)
		}
	}
	if err := errors.Join(raf.Sync(), raf.Close()); err != nil {
		t.Fatalf("Sync/Close: %v", err)
	}
	segs, err := interval.New(ranges...)
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	return task.TaskProgress{
		TotalLength:     int64(len(payload)),
		CompletedLength: segs.TotalCovered(),
		Segments:        segs,
		AcceptRanges:    true,
	}
}

func assertRecursivePartsMatch(
	t *testing.T,
	fs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	meta ports.ResolvedMetadata,
	wantBySlashPath map[string][]byte,
) {
	t.Helper()
	gotSelected := 0
	for _, tf := range meta.Files {
		if !tf.Selected {
			continue
		}
		gotSelected++
		want, ok := wantBySlashPath[tf.RelPath.SlashPath()]
		if !ok {
			t.Fatalf("unexpected downloaded recursive file %q (want keys: %v)", tf.RelPath.SlashPath(), wantBySlashPath)
		}
		gotSum, gotSize := readPartSHA256(t, fs, dir, tf.RelPath)
		if gotSize != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("recursive file %q mismatch: size=%d (want %d), sum=%x (want %x)",
				tf.RelPath.SlashPath(), gotSize, len(want), gotSum, sha256.Sum256(want))
		}
	}
	if gotSelected != len(wantBySlashPath) {
		t.Fatalf("selected recursive file count = %d, want %d", gotSelected, len(wantBySlashPath))
	}
}

// --- FTP / FTPS Concurrency, Scale-Down, Fallback & Recursion Tests ---

func TestFTP_MultiConnectionRangeStealAndNonContiguousResume(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(256*1024+513, 0xB1)
	wantSum := sha256.Sum256(payload)
	srv := startExtFTPServer(t, "u", "p", map[string][]extFTPEntry{
		"/": {{name: "big.bin", data: payload}},
	}, nil, false)
	srv.slowDelay.Store(int64(4 * time.Millisecond))
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewFTPEngine(FTPConfig{
		BaseConfig: base,
		Username:   "u",
		Password:   secret.New("p"),
	})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Multi-connection concurrent Range + dynamic stealing.
	cb := newTestCallbacks()
	sess, err := eng.Start(
		context.Background(),
		makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/big.bin"),
		multiConnTestOpts(t, 4, 16*1024),
		cb,
	)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	_ = sess.Cancel(context.Background())
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("FTP multi-conn mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	if peak := srv.peakActiveConns.Load(); peak < 2 {
		t.Fatalf("expected FTP multi-connection peakActiveConns >= 2, got %d", peak)
	}

	// Non-contiguous interval.Set resume.
	srv.slowDelay.Store(0)
	resDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	dest, err := pathalg.LocalRootedDestFromComponentsFor(base.FS.LocalPathFlavor(), "big.bin")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	seededRanges := []interval.Range{
		{Start: 0, End: 32 * 1024},
		{Start: 96 * 1024, End: 128 * 1024},
	}
	prior := seedNonContiguousFile(t, base.FS, resDir, dest, payload, seededRanges)
	resTask := makeExtTask(t, task.ProtocolFTP, resDir, "ftp://"+srv.Addr()+"/big.bin")
	resTask.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	resTask.Progress = prior

	cbRes := newTestCallbacks()
	sessRes, err := eng.Start(context.Background(), resTask, multiConnTestOpts(t, 2, 16*1024), cbRes)
	if err != nil {
		t.Fatalf("Start(resume): %v", err)
	}
	resMeta := cbRes.waitDone(t, 15*time.Second)
	if resMeta.ResetProgress {
		t.Fatal("expected non-contiguous FTP resume without ResetProgress")
	}
	gotSum, gotSize = readPartSHA256(t, base.FS, resDir, resMeta.Files[0].RelPath)
	_ = sessRes.Cancel(context.Background())
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("FTP non-contiguous resume mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	rests := srv.RestOffsets()
	if !slices.Contains(rests, 32*1024) || !slices.Contains(rests, 128*1024) {
		t.Fatalf("expected REST offsets 32768 and 131072, got %v", rests)
	}
}

func TestFTP_421ScaleDownRestFallbackTransientAndOversend(t *testing.T) {
	defer verifyNoLeaks(t)
	payload := makeTestPayload(192*1024+123, 0xB2)
	wantSum := sha256.Sum256(payload)

	t.Run("421_ScaleDown", func(t *testing.T) { runFTP421ScaleDownCase(t, payload, wantSum) })
	t.Run("REST_Rejected_Fallback", func(t *testing.T) { runFTPRestFallbackCase(t, payload, wantSum) })
	t.Run("TransientDisconnectRetry", func(t *testing.T) { runFTPTransientRetryCase(t, payload, wantSum) })
	t.Run("OversendRejected", func(t *testing.T) { runFTPOversendRejectedCase(t, payload[:16*1024]) })
}

func runFTP421ScaleDownCase(t *testing.T, payload []byte, wantSum [32]byte) {
	t.Helper()
	srv := startExtFTPServer(t, "u", "p", map[string][]extFTPEntry{"/": {{name: "cap.bin", data: payload}}}, nil, false)
	srv.maxActiveConns.Store(2)
	srv.slowDelay.Store(int64(3 * time.Millisecond))
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/cap.bin"), multiConnTestOpts(t, 4, 16*1024), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	_ = sess.Cancel(context.Background())
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("421 scale-down mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	if peak := srv.peakActiveConns.Load(); peak > 2 {
		t.Fatalf("peakActiveConns = %d exceeded server cap 2", peak)
	}
}

func runFTPRestFallbackCase(t *testing.T, payload []byte, wantSum [32]byte) {
	t.Helper()
	srv := startExtFTPServer(t, "u", "p", map[string][]extFTPEntry{"/": {{name: "norest.bin", data: payload}}}, nil, false)
	srv.rejectREST.Store(true)
	srv.slowDelay.Store(int64(2 * time.Millisecond))
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/norest.bin"), multiConnTestOpts(t, 3, 16*1024), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	_ = sess.Cancel(context.Background())
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("REST fallback mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
}

func runFTPTransientRetryCase(t *testing.T, payload []byte, wantSum [32]byte) {
	t.Helper()
	srv := startExtFTPServer(t, "u", "p", map[string][]extFTPEntry{"/": {{name: "drop.bin", data: payload}}}, nil, false)
	srv.dropMidTransfer.Store(true)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/drop.bin"), multiConnTestOpts(t, 1, 16*1024), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	_ = sess.Cancel(context.Background())
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("transient retry mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
}

func runFTPOversendRejectedCase(t *testing.T, payload []byte) {
	t.Helper()
	srv := startExtFTPServer(t, "u", "p", map[string][]extFTPEntry{"/": {{name: "over.bin", data: payload}}}, nil, false)
	srv.oversendExtraBytes.Store(512)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/over.bin"), multiConnTestOpts(t, 1, 16*1024), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, gotErr := cb.waitError(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	if !errors.Is(gotErr, ports.ErrSourceChanged) {
		t.Fatalf("oversend err = %v, want ports.ErrSourceChanged", gotErr)
	}
}

func TestFTP_RecursiveMLSDListFallbackSymlinkConnReuseAndFTPS(t *testing.T) {
	defer verifyNoLeaks(t)

	fA := makeTestPayload(12*1024, 0xC1)
	fB := makeTestPayload(18*1024+7, 0xC2)
	fC := makeTestPayload(9*1024+3, 0xC3)
	fEmpty := []byte{}
	tree := map[string][]extFTPEntry{
		"/": {{name: "pub", isDir: true}, {name: "root.bin", data: fA}},
		"/pub": {
			{name: "hello world.bin", data: fA, listStyle: "unix"},
			{name: "empty.txt", data: fEmpty, listStyle: "unix-iso"},
			{name: "sub dir", isDir: true, listStyle: "dos"},
			{name: "evil-link", isSymlink: true},
			{name: "null-dev", isSpecial: true},
			{name: "bad\x07name.bin", data: []byte("skip")},
		},
		"/pub/sub dir": {
			{name: "dos file.dat", data: fB, listStyle: "dos"},
			{name: "nosize.dat", data: fC, omitSize: true, listStyle: "unix"},
		},
	}
	wantPub := map[string][]byte{
		"pub/hello world.bin":      fA,
		"pub/empty.txt":            fEmpty,
		"pub/sub dir/dos file.dat": fB,
		"pub/sub dir/nosize.dat":   fC,
	}

	t.Run("MLSD_Explicit_AutoDetect_Root", func(t *testing.T) {
		runFTPMLSDAndRootCase(t, tree, wantPub, fA, fB, fC, fEmpty)
	})
	t.Run("LIST_Fallback_UnixAndDOS", func(t *testing.T) { runFTPLISTFallbackCase(t, tree, wantPub) })
	t.Run("ControlConnReuseAcrossSmallFiles", runFTPConnReuseCase)
	t.Run("FTPS_ExplicitTLS_MultiConnAndRecursive", func(t *testing.T) { runFTPSRecursiveCase(t, tree, wantPub) })
}

func runFTPMLSDAndRootCase(t *testing.T, tree map[string][]extFTPEntry, wantPub map[string][]byte, fA, fB, fC, fEmpty []byte) {
	t.Helper()
	srv := startExtFTPServer(t, "u", "p", tree, nil, false)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	for _, uri := range []string{"ftp://" + srv.Addr() + "/pub/", "ftp://" + srv.Addr() + "/pub"} {
		subDir, dErr := osfs.ResolveLocalDir(t.TempDir())
		if dErr != nil {
			t.Fatalf("ResolveLocalDir: %v", dErr)
		}
		cb := newTestCallbacks()
		sess, sErr := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, subDir, uri), multiConnTestOpts(t, 2, 64*1024), cb)
		if sErr != nil {
			t.Fatalf("Start(%s): %v", uri, sErr)
		}
		meta := cb.waitDone(t, 15*time.Second)
		assertRecursivePartsMatch(t, base.FS, subDir, meta, wantPub)
		_ = sess.Cancel(context.Background())
	}
	if srv.mlsdCount.Load() == 0 {
		t.Fatal("expected MLSD to be used")
	}

	cbRoot := newTestCallbacks()
	sessRoot, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/"), multiConnTestOpts(t, 2, 64*1024), cbRoot)
	if err != nil {
		t.Fatalf("Start(root): %v", err)
	}
	rootMeta := cbRoot.waitDone(t, 15*time.Second)
	assertRecursivePartsMatch(t, base.FS, dir, rootMeta, map[string][]byte{
		"127.0.0.1/root.bin":                 fA,
		"127.0.0.1/pub/hello world.bin":      fA,
		"127.0.0.1/pub/empty.txt":            fEmpty,
		"127.0.0.1/pub/sub dir/dos file.dat": fB,
		"127.0.0.1/pub/sub dir/nosize.dat":   fC,
	})
	_ = sessRoot.Cancel(context.Background())
}

func runFTPLISTFallbackCase(t *testing.T, tree map[string][]extFTPEntry, wantPub map[string][]byte) {
	t.Helper()
	srv := startExtFTPServer(t, "u", "p", tree, nil, false)
	srv.disableMLSD.Store(true)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/pub/"), multiConnTestOpts(t, 2, 64*1024), cb)
	if err != nil {
		t.Fatalf("Start(LIST fallback): %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	assertRecursivePartsMatch(t, base.FS, dir, meta, wantPub)
	_ = sess.Cancel(context.Background())
	if srv.mlsdCount.Load() != 1 || srv.listCount.Load() < 2 {
		t.Fatalf("expected 1 MLSD probe + LIST fallback, got mlsd=%d list=%d", srv.mlsdCount.Load(), srv.listCount.Load())
	}
}

func runFTPConnReuseCase(t *testing.T) {
	t.Helper()
	smallEntries := make([]extFTPEntry, 0, 12)
	want := make(map[string][]byte, 12)
	for i := range 12 {
		name := fmt.Sprintf("f%02d.bin", i)
		data := makeTestPayload(4*1024+i*13, byte(i+1))
		smallEntries = append(smallEntries, extFTPEntry{name: name, data: data})
		want["batch/"+name] = data
	}
	srv := startExtFTPServer(t, "u", "p", map[string][]extFTPEntry{"/batch": smallEntries}, nil, false)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/batch/"), multiConnTestOpts(t, 2, 64*1024), cb)
	if err != nil {
		t.Fatalf("Start(batch): %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	assertRecursivePartsMatch(t, base.FS, dir, meta, want)
	_ = sess.Cancel(context.Background())

	if gotConns := srv.totalControlConns.Load(); gotConns > 2 {
		t.Fatalf("expected FTP control conn reuse (totalControlConns <= 2 for 12 files), got %d", gotConns)
	}
	if gotRetr := srv.totalRetrCount.Load(); gotRetr != 12 {
		t.Fatalf("totalRetrCount = %d, want 12", gotRetr)
	}
}

func runFTPSRecursiveCase(t *testing.T, tree map[string][]extFTPEntry, wantPub map[string][]byte) {
	t.Helper()
	tlsMat := generateLoopbackTLS(t)
	srv := startExtFTPServer(t, "u", "p", tree, tlsMat.serverCfg, false)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("p"), TLSConfig: tlsMat.clientCfg})
	if err != nil {
		t.Fatalf("NewFTPEngine(ftps): %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftps://"+srv.Addr()+"/pub/"), multiConnTestOpts(t, 2, 64*1024), cb)
	if err != nil {
		t.Fatalf("Start(ftps recursive): %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	assertRecursivePartsMatch(t, base.FS, dir, meta, wantPub)
	_ = sess.Cancel(context.Background())
}

func TestFTP_RecursiveLimitsEmptyDirAndResume(t *testing.T) {
	defer verifyNoLeaks(t)

	f1 := makeTestPayload(32*1024, 0xD1)
	f2 := makeTestPayload(32*1024, 0xD2)
	srv := startExtFTPServer(t, "u", "p", map[string][]extFTPEntry{
		"/empty": {},
		"/deep": {
			{name: "d1", isDir: true},
		},
		"/deep/d1": {
			{name: "d2", isDir: true},
		},
		"/deep/d1/d2": {
			{name: "leaf.bin", data: f1},
		},
		"/many": {
			{name: "a.bin", data: f1},
			{name: "b.bin", data: f2},
			{name: "c.bin", data: f1},
		},
	}, nil, false)
	defer srv.Close()

	base, dir := newTestInfra(t)

	// Empty dir -> ErrEmptyDirectory.
	eng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()
	runExtDownloadExpectErr(t, eng, "ftp://"+srv.Addr()+"/empty/", ErrEmptyDirectory)

	// Depth limit exceeded.
	baseDepth := base
	baseDepth.MaxRecursiveDepth = 1
	depthEng, err := NewFTPEngine(FTPConfig{BaseConfig: baseDepth, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine(depth): %v", err)
	}
	defer func() { _ = depthEng.Close() }()
	runExtDownloadExpectErr(t, depthEng, "ftp://"+srv.Addr()+"/deep/", ErrRecursiveLimitExceeded)

	// File count limit exceeded.
	baseFiles := base
	baseFiles.MaxRecursiveFiles = 2
	filesEng, err := NewFTPEngine(FTPConfig{BaseConfig: baseFiles, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine(files): %v", err)
	}
	defer func() { _ = filesEng.Close() }()
	runExtDownloadExpectErr(t, filesEng, "ftp://"+srv.Addr()+"/many/", ErrRecursiveLimitExceeded)

	// Listing bytes limit exceeded.
	baseBytes := base
	baseBytes.MaxListingBytes = 32
	bytesEng, err := NewFTPEngine(FTPConfig{BaseConfig: baseBytes, Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewFTPEngine(bytes): %v", err)
	}
	defer func() { _ = bytesEng.Close() }()
	runExtDownloadExpectErr(t, bytesEng, "ftp://"+srv.Addr()+"/many/", ErrRecursiveLimitExceeded)

	// Recursive resume across restart (seed file 1 complete + half of file 2).
	cbFirst := newTestCallbacks()
	firstSess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/many/"), multiConnTestOpts(t, 2, 64*1024), cbFirst)
	if err != nil {
		t.Fatalf("Start(first): %v", err)
	}
	firstMeta := cbFirst.waitDone(t, 15*time.Second)
	_ = firstSess.Cancel(context.Background())

	resDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	seedNonContiguousFile(t, base.FS, resDir, firstMeta.Files[0].RelPath, f1, []interval.Range{{Start: 0, End: int64(len(f1))}})
	seedNonContiguousFile(t, base.FS, resDir, firstMeta.Files[1].RelPath, f2, []interval.Range{{Start: 0, End: 16 * 1024}})
	priorSegs, err := interval.New(interval.Range{Start: 0, End: int64(len(f1)) + 16*1024})
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	resTask := makeExtTask(t, task.ProtocolFTP, resDir, "ftp://"+srv.Addr()+"/many/")
	resTask.Progress = task.TaskProgress{
		TotalLength:     firstMeta.TotalLength,
		CompletedLength: priorSegs.TotalCovered(),
		Segments:        priorSegs,
		ETag:            firstMeta.ETag,
		AcceptRanges:    true,
	}

	retrBefore := srv.totalRetrCount.Load()
	cbRes := newTestCallbacks()
	resSess, err := eng.Start(context.Background(), resTask, multiConnTestOpts(t, 2, 64*1024), cbRes)
	if err != nil {
		t.Fatalf("Start(recursive resume): %v", err)
	}
	resMeta := cbRes.waitDone(t, 15*time.Second)
	if resMeta.ResetProgress {
		t.Fatal("expected recursive FTP resume without ResetProgress")
	}
	assertRecursivePartsMatch(t, base.FS, resDir, resMeta, map[string][]byte{
		"many/a.bin": f1,
		"many/b.bin": f2,
		"many/c.bin": f1,
	})
	_ = resSess.Cancel(context.Background())
	// File a.bin was already complete so only b.bin (tail) and c.bin should be RETR'd!
	if deltaRetr := srv.totalRetrCount.Load() - retrBefore; deltaRetr != 2 {
		t.Fatalf("expected 2 RETRs on recursive resume (skip completed a.bin), got %d", deltaRetr)
	}
}

// --- SFTP v3 Multi-Connection, Short-Read, Scale-Down & Recursion Tests ---

func TestSFTP_MultiConnectionRangeStealScaleDownAndResume(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(256*1024+777, 0xE1)
	wantSum := sha256.Sum256(payload)
	nodes := map[string]extSFTPNode{
		"/":        {mode: sftpModeDir | 0o755},
		"/big.bin": {mode: sftpModeReg | 0o644, data: payload},
	}

	t.Run("MultiConnPipelinedAndShortReadCap", func(t *testing.T) {
		runSFTPMultiConnAndResumeCase(t, nodes, payload, wantSum)
	})
	t.Run("MaxStartupsScaleDownAndTransientReconnect", func(t *testing.T) {
		runSFTPScaleDownCase(t, nodes, payload, wantSum)
	})
}

func runSFTPMultiConnAndResumeCase(t *testing.T, nodes map[string]extSFTPNode, payload []byte, wantSum [32]byte) {
	t.Helper()
	srv := startExtSFTPServer(t, "u", "p", nodes)
	srv.maxReadBytes.Store(11 * 1024)
	srv.slowReadDelay.Store(int64(5 * time.Millisecond))
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: ssh.FixedHostKey(srv.HostKey()),
		Username:        "u",
		Password:        secret.New("p"),
		ReadChunkSize:   16 * 1024,
		PipelineDepth:   4,
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+srv.Addr()+"/big.bin"), multiConnTestOpts(t, 4, 16*1024), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	_ = sess.Cancel(context.Background())
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("SFTP multi-conn mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	if peak := srv.peakActiveConns.Load(); peak < 2 {
		t.Fatalf("expected SFTP multi-conn peakActiveConns >= 2, got %d", peak)
	}

	srv.slowReadDelay.Store(0)
	resDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	dest, err := pathalg.LocalRootedDestFromComponentsFor(base.FS.LocalPathFlavor(), "big.bin")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	prior := seedNonContiguousFile(t, base.FS, resDir, dest, payload, []interval.Range{
		{Start: 0, End: 32 * 1024},
		{Start: 128 * 1024, End: 160 * 1024},
	})
	resTask := makeExtTask(t, task.ProtocolSFTP, resDir, "sftp://"+srv.Addr()+"/big.bin")
	resTask.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	resTask.Progress = prior

	cbRes := newTestCallbacks()
	sessRes, err := eng.Start(context.Background(), resTask, multiConnTestOpts(t, 2, 16*1024), cbRes)
	if err != nil {
		t.Fatalf("Start(resume): %v", err)
	}
	resMeta := cbRes.waitDone(t, 15*time.Second)
	if resMeta.ResetProgress {
		t.Fatal("expected SFTP non-contiguous resume without ResetProgress")
	}
	gotSum, gotSize = readPartSHA256(t, base.FS, resDir, resMeta.Files[0].RelPath)
	_ = sessRes.Cancel(context.Background())
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("SFTP non-contiguous resume mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
}

func runSFTPScaleDownCase(t *testing.T, nodes map[string]extSFTPNode, payload []byte, wantSum [32]byte) {
	t.Helper()
	srv := startExtSFTPServer(t, "u", "p", nodes)
	srv.maxActiveConns.Store(2)
	srv.slowReadDelay.Store(int64(2 * time.Millisecond))
	srv.dropConnOnce.Store(true)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: ssh.FixedHostKey(srv.HostKey()),
		Username:        "u",
		Password:        secret.New("p"),
		ReadChunkSize:   16 * 1024,
		PipelineDepth:   4,
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+srv.Addr()+"/big.bin"), multiConnTestOpts(t, 4, 16*1024), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	_ = sess.Cancel(context.Background())
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("SFTP scale-down/retry mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	if peak := srv.peakActiveConns.Load(); peak > 2 {
		t.Fatalf("peakActiveConns = %d exceeded server cap 2", peak)
	}
}

func TestSFTP_RecursiveAutoDetectRootLstatSymlinkReuseAndLimits(t *testing.T) {
	defer verifyNoLeaks(t)

	fA := makeTestPayload(14*1024+11, 0xF1)
	fB := makeTestPayload(22*1024+19, 0xF2)
	fEmpty := []byte{}
	nodes := map[string]extSFTPNode{
		"/":                {mode: sftpModeDir | 0o755},
		"/root.dat":        {mode: sftpModeReg | 0o644, data: fA},
		"/pub":             {mode: sftpModeDir | 0o755},
		"/pub/alpha.bin":   {mode: sftpModeReg | 0o644, data: fA},
		"/pub/zero.bin":    {mode: sftpModeReg | 0o644, data: fEmpty},
		"/pub/link-out":    {mode: sftpModeLnk | 0o777},
		"/pub/pipe.fifo":   {mode: 0o010644},
		"/pub/sub":         {mode: sftpModeDir | 0o755},
		"/pub/sub/b.bin":   {mode: sftpModeReg | 0o644, data: fB},
		"/empty":           {mode: sftpModeDir | 0o755},
		"/deep":            {mode: sftpModeDir | 0o755},
		"/deep/d1":         {mode: sftpModeDir | 0o755},
		"/deep/d1/d2":      {mode: sftpModeDir | 0o755},
		"/deep/d1/d2/x.bi": {mode: sftpModeReg | 0o644, data: fA},
	}
	wantPub := map[string][]byte{"pub/alpha.bin": fA, "pub/zero.bin": fEmpty, "pub/sub/b.bin": fB}

	t.Run("ExplicitDir_AutoDetect_RejectOpenDir_Root", func(t *testing.T) {
		runSFTPRecursiveDetectAndRootCase(t, nodes, wantPub, fA, fB, fEmpty)
	})
	t.Run("ReadDirOmitsAttrs_LstatFallback", func(t *testing.T) { runSFTPLstatFallbackCase(t, nodes, wantPub) })
	t.Run("SessionReuseAcrossSmallFiles", runSFTPSessionReuseCase)
	t.Run("EmptyDir_Limits_And_Resume", func(t *testing.T) { runSFTPLimitsAndResumeCase(t, nodes, wantPub, fA, fB) })
}

func runSFTPRecursiveDetectAndRootCase(t *testing.T, nodes map[string]extSFTPNode, wantPub map[string][]byte, fA, fB, fEmpty []byte) {
	t.Helper()
	srv := startExtSFTPServer(t, "u", "p", nodes)
	srv.readdirBatchSize.Store(2)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewSFTPEngine(SFTPConfig{BaseConfig: base, HostKeyCallback: ssh.FixedHostKey(srv.HostKey()), Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cases := []struct {
		uri           string
		rejectOpenDir bool
	}{
		{"sftp://" + srv.Addr() + "/pub/", false},
		{"sftp://" + srv.Addr() + "/pub", false},
		{"sftp://" + srv.Addr() + "/pub", true},
	}
	for _, tc := range cases {
		srv.rejectOpenOnDir.Store(tc.rejectOpenDir)
		subDir, dErr := osfs.ResolveLocalDir(t.TempDir())
		if dErr != nil {
			t.Fatalf("ResolveLocalDir: %v", dErr)
		}
		cb := newTestCallbacks()
		sess, sErr := eng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, subDir, tc.uri), multiConnTestOpts(t, 2, 64*1024), cb)
		if sErr != nil {
			t.Fatalf("Start(%s, rejectOpen=%v): %v", tc.uri, tc.rejectOpenDir, sErr)
		}
		meta := cb.waitDone(t, 15*time.Second)
		assertRecursivePartsMatch(t, base.FS, subDir, meta, wantPub)
		_ = sess.Cancel(context.Background())
	}
	if srv.statCount.Load() == 0 {
		t.Fatal("expected STAT fallback when OPEN on directory was rejected")
	}

	srv.rejectOpenOnDir.Store(false)
	rootOpts := multiConnTestOpts(t, 2, 64*1024)
	rootOpts.Out = algebraic.Some("myroot")
	cbRoot := newTestCallbacks()
	sessRoot, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+srv.Addr()+"/"), rootOpts, cbRoot)
	if err != nil {
		t.Fatalf("Start(root): %v", err)
	}
	rootMeta := cbRoot.waitDone(t, 15*time.Second)
	assertRecursivePartsMatch(t, base.FS, dir, rootMeta, map[string][]byte{
		"myroot/root.dat":        fA,
		"myroot/pub/alpha.bin":   fA,
		"myroot/pub/zero.bin":    fEmpty,
		"myroot/pub/sub/b.bin":   fB,
		"myroot/deep/d1/d2/x.bi": fA,
	})
	_ = sessRoot.Cancel(context.Background())
}

func runSFTPLstatFallbackCase(t *testing.T, nodes map[string]extSFTPNode, wantPub map[string][]byte) {
	t.Helper()
	srv := startExtSFTPServer(t, "u", "p", nodes)
	srv.omitReadDirAttrs.Store(true)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewSFTPEngine(SFTPConfig{BaseConfig: base, HostKeyCallback: ssh.FixedHostKey(srv.HostKey()), Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+srv.Addr()+"/pub/"), multiConnTestOpts(t, 2, 64*1024), cb)
	if err != nil {
		t.Fatalf("Start(lstat fallback): %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	assertRecursivePartsMatch(t, base.FS, dir, meta, wantPub)
	_ = sess.Cancel(context.Background())
	if srv.lstatCount.Load() < 5 {
		t.Fatalf("expected LSTAT fallback calls >= 5, got %d", srv.lstatCount.Load())
	}
}

func runSFTPSessionReuseCase(t *testing.T) {
	t.Helper()
	batchNodes := map[string]extSFTPNode{"/": {mode: sftpModeDir | 0o755}, "/batch": {mode: sftpModeDir | 0o755}}
	want := make(map[string][]byte, 12)
	for i := range 12 {
		name := fmt.Sprintf("item%02d.bin", i)
		data := makeTestPayload(5*1024+i*17, byte(0x40+i))
		batchNodes["/batch/"+name] = extSFTPNode{mode: sftpModeReg | 0o644, data: data}
		want["batch/"+name] = data
	}
	srv := startExtSFTPServer(t, "u", "p", batchNodes)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewSFTPEngine(SFTPConfig{BaseConfig: base, HostKeyCallback: ssh.FixedHostKey(srv.HostKey()), Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+srv.Addr()+"/batch/"), multiConnTestOpts(t, 2, 64*1024), cb)
	if err != nil {
		t.Fatalf("Start(batch): %v", err)
	}
	meta := cb.waitDone(t, 15*time.Second)
	assertRecursivePartsMatch(t, base.FS, dir, meta, want)
	_ = sess.Cancel(context.Background())

	if gotConns := srv.totalSSHConns.Load(); gotConns > 2 {
		t.Fatalf("expected SFTP SSH session reuse (totalSSHConns <= 2 for 12 files), got %d", gotConns)
	}
	if gotOpens := srv.totalOpenCount.Load(); gotOpens != 12 {
		t.Fatalf("totalOpenCount = %d, want 12", gotOpens)
	}
}

func runSFTPLimitsAndResumeCase(t *testing.T, nodes map[string]extSFTPNode, wantPub map[string][]byte, fA, fB []byte) {
	t.Helper()
	srv := startExtSFTPServer(t, "u", "p", nodes)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewSFTPEngine(SFTPConfig{BaseConfig: base, HostKeyCallback: ssh.FixedHostKey(srv.HostKey()), Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()
	runExtDownloadExpectErr(t, eng, "sftp://"+srv.Addr()+"/empty/", ErrEmptyDirectory)

	baseDepth := base
	baseDepth.MaxRecursiveDepth = 1
	depthEng, err := NewSFTPEngine(SFTPConfig{BaseConfig: baseDepth, HostKeyCallback: ssh.FixedHostKey(srv.HostKey()), Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewSFTPEngine(depth): %v", err)
	}
	defer func() { _ = depthEng.Close() }()
	runExtDownloadExpectErr(t, depthEng, "sftp://"+srv.Addr()+"/deep/", ErrRecursiveLimitExceeded)

	baseFiles := base
	baseFiles.MaxRecursiveFiles = 2
	filesEng, err := NewSFTPEngine(SFTPConfig{BaseConfig: baseFiles, HostKeyCallback: ssh.FixedHostKey(srv.HostKey()), Username: "u", Password: secret.New("p")})
	if err != nil {
		t.Fatalf("NewSFTPEngine(files): %v", err)
	}
	defer func() { _ = filesEng.Close() }()
	runExtDownloadExpectErr(t, filesEng, "sftp://"+srv.Addr()+"/pub/", ErrRecursiveLimitExceeded)

	cb1 := newTestCallbacks()
	s1, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+srv.Addr()+"/pub/"), multiConnTestOpts(t, 2, 64*1024), cb1)
	if err != nil {
		t.Fatalf("Start(first): %v", err)
	}
	meta1 := cb1.waitDone(t, 15*time.Second)
	_ = s1.Cancel(context.Background())

	resDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	seedNonContiguousFile(t, base.FS, resDir, meta1.Files[0].RelPath, fA, []interval.Range{{Start: 0, End: int64(len(fA))}})
	seedNonContiguousFile(t, base.FS, resDir, meta1.Files[1].RelPath, fB, []interval.Range{{Start: 0, End: 8 * 1024}})
	priorSegs, err := interval.New(interval.Range{Start: 0, End: int64(len(fA)) + 8*1024})
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	resTask := makeExtTask(t, task.ProtocolSFTP, resDir, "sftp://"+srv.Addr()+"/pub/")
	resTask.Progress = task.TaskProgress{
		TotalLength:     meta1.TotalLength,
		CompletedLength: priorSegs.TotalCovered(),
		Segments:        priorSegs,
		ETag:            meta1.ETag,
		AcceptRanges:    true,
	}

	opensBefore := srv.totalOpenCount.Load()
	cb2 := newTestCallbacks()
	s2, err := eng.Start(context.Background(), resTask, multiConnTestOpts(t, 2, 64*1024), cb2)
	if err != nil {
		t.Fatalf("Start(resume): %v", err)
	}
	meta2 := cb2.waitDone(t, 15*time.Second)
	if meta2.ResetProgress {
		t.Fatal("expected SFTP recursive resume without ResetProgress")
	}
	assertRecursivePartsMatch(t, base.FS, resDir, meta2, wantPub)
	_ = s2.Cancel(context.Background())
	if deltaOpens := srv.totalOpenCount.Load() - opensBefore; deltaOpens != 1 {
		t.Fatalf("expected 1 remote OPEN on SFTP recursive resume, got %d", deltaOpens)
	}
}

func TestFTP_ReconnectSetupTransientRetryAndDuplicateListingDedup(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("FTPS_ReconnectSetupTransientRetry", func(t *testing.T) {
		tlsMat := generateLoopbackTLS(t)
		payload := makeTestPayload(192*1024+97, 0xA9)
		wantSum := sha256.Sum256(payload)
		srv := startExtFTPServer(t, "u", "p", map[string][]extFTPEntry{
			"/": {{name: "ftps-retry.bin", data: payload}},
		}, tlsMat.serverCfg, false)
		// Drop once during explicit TLS handshake, once during PROT P, and once during TYPE I on reconnects/secondary workers.
		srv.dropMidTransfer.Store(true)
		srv.dropReconnectAuthTLSOnce.Store(true)
		srv.dropReconnectProtOnce.Store(true)
		srv.dropReconnectTypeOnce.Store(true)
		srv.slowDelay.Store(int64(2 * time.Millisecond))
		defer srv.Close()

		base, dir := newTestInfra(t)
		eng, err := NewFTPEngine(FTPConfig{
			BaseConfig: base,
			Username:   "u",
			Password:   secret.New("p"),
			TLSConfig:  tlsMat.clientCfg,
		})
		if err != nil {
			t.Fatalf("NewFTPEngine: %v", err)
		}
		defer func() { _ = eng.Close() }()

		opts := multiConnTestOpts(t, 2, 16*1024)
		opts.MaxTries = 8
		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftps://"+srv.Addr()+"/ftps-retry.bin"), opts, cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		meta := cb.waitDone(t, 15*time.Second)
		gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
		_ = sess.Cancel(context.Background())
		if gotSize != int64(len(payload)) || gotSum != wantSum {
			t.Fatalf("FTPS reconnect retry mismatch: size=%d, sum=%x", gotSize, gotSum)
		}
	})

	t.Run("DuplicateFileRowsDedup", func(t *testing.T) {
		f1 := makeTestPayload(8*1024, 0xAA)
		srv := startExtFTPServer(t, "u", "p", map[string][]extFTPEntry{
			"/dup": {
				{name: "same.bin", data: f1},
				{name: "same.bin", data: f1},
			},
		}, nil, false)
		defer srv.Close()

		base, dir := newTestInfra(t)
		eng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("p")})
		if err != nil {
			t.Fatalf("NewFTPEngine: %v", err)
		}
		defer func() { _ = eng.Close() }()

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/dup/"), multiConnTestOpts(t, 1, 64*1024), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		meta := cb.waitDone(t, 15*time.Second)
		assertRecursivePartsMatch(t, base.FS, dir, meta, map[string][]byte{"dup/same.bin": f1})
		_ = sess.Cancel(context.Background())
	})
}

func TestSFTP_RecursiveMaxListingBytesAndDuplicateDedup(t *testing.T) {
	defer verifyNoLeaks(t)

	f1 := makeTestPayload(10*1024, 0xAB)
	nodes := map[string]extSFTPNode{
		"/":            {mode: sftpModeDir | 0o755},
		"/pub":         {mode: sftpModeDir | 0o755},
		"/pub/one.bin": {mode: sftpModeReg | 0o644, data: f1},
		"/fanout":      {mode: sftpModeDir | 0o755},
	}
	for i := range 20 {
		nodes[fmt.Sprintf("/fanout/empty-%02d", i)] = extSFTPNode{mode: sftpModeDir | 0o755}
	}

	t.Run("MaxListingBytesExceeded", func(t *testing.T) {
		srv := startExtSFTPServer(t, "u", "p", nodes)
		defer srv.Close()

		base, _ := newTestInfra(t)
		base.MaxListingBytes = 128
		eng, err := NewSFTPEngine(SFTPConfig{
			BaseConfig:      base,
			HostKeyCallback: ssh.FixedHostKey(srv.HostKey()),
			Username:        "u",
			Password:        secret.New("p"),
		})
		if err != nil {
			t.Fatalf("NewSFTPEngine: %v", err)
		}
		defer func() { _ = eng.Close() }()

		// Even empty-subdir fanout with 0 files must fail closed once listing wire bytes exceed MaxListingBytes.
		runExtDownloadExpectErr(t, eng, "sftp://"+srv.Addr()+"/fanout/", ErrRecursiveLimitExceeded)
	})

	t.Run("DuplicateReadDirEntriesDedup", func(t *testing.T) {
		srv := startExtSFTPServer(t, "u", "p", nodes)
		srv.duplicateReadDirEntries.Store(true)
		defer srv.Close()

		base, dir := newTestInfra(t)
		eng, err := NewSFTPEngine(SFTPConfig{
			BaseConfig:      base,
			HostKeyCallback: ssh.FixedHostKey(srv.HostKey()),
			Username:        "u",
			Password:        secret.New("p"),
		})
		if err != nil {
			t.Fatalf("NewSFTPEngine: %v", err)
		}
		defer func() { _ = eng.Close() }()

		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+srv.Addr()+"/pub/"), multiConnTestOpts(t, 1, 64*1024), cb)
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		meta := cb.waitDone(t, 15*time.Second)
		assertRecursivePartsMatch(t, base.FS, dir, meta, map[string][]byte{"pub/one.bin": f1})
		_ = sess.Cancel(context.Background())
	})
}
