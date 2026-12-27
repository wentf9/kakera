package extproto

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

const (
	sftpVersion3 = 3

	sshFXPInit    = 1
	sshFXPVersion = 2
	sshFXPOpen    = 3
	sshFXPClose   = 4
	sshFXPRead    = 5
	sshFXPLstat   = 7
	sshFXPFstat   = 8
	sshFXPOpendir = 11
	sshFXPReaddir = 12
	sshFXPStat    = 17
	sshFXPStatus  = 101
	sshFXPHandle  = 102
	sshFXPData    = 103
	sshFXPName    = 104
	sshFXPAttrs   = 105

	sshFXFRead = 0x00000001

	sshFXOK               = 0
	sshFXEOF              = 1
	sshFXNoSuchFile       = 2
	sshFXPermissionDenied = 3
	sshFXFailure          = 4
	sshFXOpUnsupported    = 8

	sshFilexferEmptyAttrFlags = 0
	sshFilexferAttrSize       = 0x00000001
	sshFilexferAttrUIDGID     = 0x00000002
	sshFilexferAttrPerms      = 0x00000004
	sshFilexferAttrACModTime  = 0x00000008
	sshFilexferAttrExtended   = 0x80000000

	sftpModeTypeMask = 0o170000
	sftpModeDir      = 0o040000
	sftpModeReg      = 0o100000
	sftpModeLnk      = 0o120000

	maxSFTPPacketBytes = 4 * miB
)

type sftpFileAttrs struct {
	size     int64
	hasSize  bool
	mode     uint32
	hasMode  bool
	mtime    uint32
	hasMTime bool
}

func (a sftpFileAttrs) isDir() bool     { return a.hasMode && (a.mode&sftpModeTypeMask) == sftpModeDir }
func (a sftpFileAttrs) isRegular() bool { return a.hasMode && (a.mode&sftpModeTypeMask) == sftpModeReg }
func (a sftpFileAttrs) isSymlink() bool { return a.hasMode && (a.mode&sftpModeTypeMask) == sftpModeLnk }

type sftpDirEntry struct {
	name     string
	longName string
	attrs    sftpFileAttrs
}

type sftpWireClient struct {
	r      io.Reader
	w      io.Writer
	nextID uint32
}

func newSFTPWireClient(r io.Reader, w io.Writer) *sftpWireClient {
	return &sftpWireClient{r: r, w: w}
}

func (c *sftpWireClient) nextReqID() uint32 {
	c.nextID++
	return c.nextID
}

func (c *sftpWireClient) init() error {
	var payload [4]byte
	binary.BigEndian.PutUint32(payload[:], sftpVersion3)
	if err := c.writePacket(sshFXPInit, payload[:]); err != nil {
		return wrapRedactedErr(ErrProtocol, "SFTP INIT send failed", err)
	}
	pktType, body, err := c.readPacket()
	if err != nil {
		return wrapRedactedErr(ErrProtocol, "SFTP VERSION read failed", err)
	}
	if pktType != sshFXPVersion || len(body) < 4 {
		return wrapRedactedErr(ErrProtocol, fmt.Sprintf("unexpected SFTP init response type %d", pktType), nil)
	}
	version := binary.BigEndian.Uint32(body[:4])
	if version < sftpVersion3 {
		return wrapRedactedErr(ErrProtocol, fmt.Sprintf("unsupported SFTP server version %d", version), nil)
	}
	return nil
}

func (c *sftpWireClient) openRead(remotePath string) ([]byte, error) {
	reqID := c.nextReqID()
	payload := buildSFTPOpenReadPayload(reqID, remotePath)
	if err := c.writePacket(sshFXPOpen, payload); err != nil {
		return nil, wrapRedactedErr(ErrProtocol, "SFTP OPEN send failed", err)
	}
	pktType, body, err := c.readPacket()
	if err != nil {
		return nil, wrapRedactedErr(ErrProtocol, "SFTP OPEN reply read failed", err)
	}
	return parseHandleReply(reqID, pktType, body)
}

func (c *sftpWireClient) fstat(handle []byte) (sftpFileAttrs, error) {
	reqID := c.nextReqID()
	payload := buildSFTPHandleReqPayload(reqID, handle)
	if err := c.writePacket(sshFXPFstat, payload); err != nil {
		return sftpFileAttrs{}, wrapRedactedErr(ErrProtocol, "SFTP FSTAT send failed", err)
	}
	pktType, body, err := c.readPacket()
	if err != nil {
		return sftpFileAttrs{}, wrapRedactedErr(ErrProtocol, "SFTP FSTAT reply read failed", err)
	}
	return parseAttrsReply(reqID, pktType, body)
}

func (c *sftpWireClient) lstat(remotePath string) (sftpFileAttrs, error) {
	reqID := c.nextReqID()
	payload := buildSFTPPathReqPayload(reqID, remotePath)
	if err := c.writePacket(sshFXPLstat, payload); err != nil {
		return sftpFileAttrs{}, wrapRedactedErr(ErrProtocol, "SFTP LSTAT send failed", err)
	}
	pktType, body, err := c.readPacket()
	if err != nil {
		return sftpFileAttrs{}, wrapRedactedErr(ErrProtocol, "SFTP LSTAT reply read failed", err)
	}
	return parseAttrsReplyOp("LSTAT", reqID, pktType, body)
}

func (c *sftpWireClient) stat(remotePath string) (sftpFileAttrs, error) {
	reqID := c.nextReqID()
	payload := buildSFTPPathReqPayload(reqID, remotePath)
	if err := c.writePacket(sshFXPStat, payload); err != nil {
		return sftpFileAttrs{}, wrapRedactedErr(ErrProtocol, "SFTP STAT send failed", err)
	}
	pktType, body, err := c.readPacket()
	if err != nil {
		return sftpFileAttrs{}, wrapRedactedErr(ErrProtocol, "SFTP STAT reply read failed", err)
	}
	return parseAttrsReplyOp("STAT", reqID, pktType, body)
}

func (c *sftpWireClient) openDir(remotePath string) ([]byte, error) {
	reqID := c.nextReqID()
	payload := buildSFTPPathReqPayload(reqID, remotePath)
	if err := c.writePacket(sshFXPOpendir, payload); err != nil {
		return nil, wrapRedactedErr(ErrProtocol, "SFTP OPENDIR send failed", err)
	}
	pktType, body, err := c.readPacket()
	if err != nil {
		return nil, wrapRedactedErr(ErrProtocol, "SFTP OPENDIR reply read failed", err)
	}
	return parseHandleReplyOp("OPENDIR", reqID, pktType, body)
}

func (c *sftpWireClient) readDir(handle []byte) (entries []sftpDirEntry, wireBytes int64, eof bool, err error) {
	reqID := c.nextReqID()
	payload := buildSFTPHandleReqPayload(reqID, handle)
	if err := c.writePacket(sshFXPReaddir, payload); err != nil {
		return nil, 0, false, wrapRedactedErr(ErrProtocol, "SFTP READDIR send failed", err)
	}
	pktType, body, err := c.readPacket()
	if err != nil {
		return nil, 0, false, wrapRedactedErr(ErrProtocol, "SFTP READDIR reply read failed", err)
	}
	// Wire frame size = 4-byte length prefix + 1-byte type + body length.
	wireBytes = int64(len(body)) + 5
	entries, eof, err = parseNameReply(reqID, pktType, body)
	return entries, wireBytes, eof, err
}

func (c *sftpWireClient) readAt(handle []byte, offset uint64, length uint32) (data []byte, eof bool, err error) {
	reqID := c.nextReqID()
	payload := buildSFTPReadPayload(reqID, handle, offset, length)
	if err := c.writePacket(sshFXPRead, payload); err != nil {
		return nil, false, wrapRedactedErr(ErrProtocol, "SFTP READ send failed", err)
	}
	pktType, body, err := c.readPacket()
	if err != nil {
		return nil, false, wrapRedactedErr(ErrProtocol, "SFTP READ reply read failed", err)
	}
	return parseReadReply(reqID, pktType, body)
}

func (c *sftpWireClient) closeHandle(handle []byte) error {
	if len(handle) == 0 {
		return nil
	}
	reqID := c.nextReqID()
	payload := buildSFTPHandleReqPayload(reqID, handle)
	if err := c.writePacket(sshFXPClose, payload); err != nil {
		return err
	}
	pktType, body, err := c.readPacket()
	if err != nil {
		return err
	}
	return parseCloseReply(reqID, pktType, body)
}

func (c *sftpWireClient) writePacket(pktType byte, payload []byte) error {
	return writeSFTPPacket(c.w, pktType, payload)
}

func (c *sftpWireClient) readPacket() (byte, []byte, error) {
	return readSFTPPacket(c.r)
}

func buildSFTPOpenReadPayload(reqID uint32, remotePath string) []byte {
	payload := make([]byte, 0, 4+4+len(remotePath)+4+4)
	payload = binary.BigEndian.AppendUint32(payload, reqID)
	payload = appendSFTPString(payload, []byte(remotePath))
	payload = binary.BigEndian.AppendUint32(payload, sshFXFRead)
	payload = binary.BigEndian.AppendUint32(payload, sshFilexferEmptyAttrFlags)
	return payload
}

func buildSFTPHandleReqPayload(reqID uint32, handle []byte) []byte {
	payload := make([]byte, 0, 4+4+len(handle))
	payload = binary.BigEndian.AppendUint32(payload, reqID)
	payload = appendSFTPString(payload, handle)
	return payload
}

func buildSFTPPathReqPayload(reqID uint32, remotePath string) []byte {
	payload := make([]byte, 0, 4+4+len(remotePath))
	payload = binary.BigEndian.AppendUint32(payload, reqID)
	payload = appendSFTPString(payload, []byte(remotePath))
	return payload
}

func buildSFTPReadPayload(reqID uint32, handle []byte, offset uint64, length uint32) []byte {
	payload := make([]byte, 0, 4+4+len(handle)+8+4)
	payload = binary.BigEndian.AppendUint32(payload, reqID)
	payload = appendSFTPString(payload, handle)
	payload = binary.BigEndian.AppendUint64(payload, offset)
	payload = binary.BigEndian.AppendUint32(payload, length)
	return payload
}

func writeSFTPPacket(w io.Writer, pktType byte, payload []byte) error {
	frameLen := 1 + len(payload)
	if frameLen > maxSFTPPacketBytes {
		return fmt.Errorf("SFTP outgoing packet exceeds cap (%d bytes)", frameLen)
	}
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], uint32(frameLen))
	hdr[4] = pktType
	if err := writeAllWriter(w, hdr[:]); err != nil {
		return err
	}
	return writeAllWriter(w, payload)
}

func readSFTPPacket(r io.Reader) (byte, []byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return 0, nil, err
	}
	frameLen := binary.BigEndian.Uint32(lenBuf[:])
	if frameLen < 1 || frameLen > maxSFTPPacketBytes {
		return 0, nil, fmt.Errorf("invalid SFTP frame length %d", frameLen)
	}
	buf := make([]byte, frameLen)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

func parseHandleReply(wantID uint32, pktType byte, body []byte) ([]byte, error) {
	return parseHandleReplyOp("OPEN", wantID, pktType, body)
}

func parseHandleReplyOp(op string, wantID uint32, pktType byte, body []byte) ([]byte, error) {
	if pktType == sshFXPStatus {
		code, msg, err := parseStatusBody(wantID, body)
		if err != nil {
			return nil, err
		}
		return nil, mapSFTPStatusError(op, code, msg)
	}
	if pktType != sshFXPHandle {
		return nil, wrapRedactedErr(ErrProtocol, fmt.Sprintf("expected SFTP HANDLE, got type %d", pktType), nil)
	}
	gotID, rest, err := readUint32(body)
	if err != nil || gotID != wantID {
		return nil, wrapRedactedErr(ErrProtocol, "SFTP HANDLE request ID mismatch", err)
	}
	handle, _, err := readSFTPString(rest)
	if err != nil || len(handle) == 0 {
		return nil, wrapRedactedErr(ErrProtocol, "invalid SFTP HANDLE payload", err)
	}
	return handle, nil
}

func parseAttrsReply(wantID uint32, pktType byte, body []byte) (sftpFileAttrs, error) {
	return parseAttrsReplyOp("FSTAT", wantID, pktType, body)
}

func parseAttrsReplyOp(op string, wantID uint32, pktType byte, body []byte) (sftpFileAttrs, error) {
	if pktType == sshFXPStatus {
		code, msg, err := parseStatusBody(wantID, body)
		if err != nil {
			return sftpFileAttrs{}, err
		}
		return sftpFileAttrs{}, mapSFTPStatusError(op, code, msg)
	}
	if pktType != sshFXPAttrs {
		return sftpFileAttrs{}, wrapRedactedErr(ErrProtocol, fmt.Sprintf("expected SFTP ATTRS, got type %d", pktType), nil)
	}
	gotID, rest, err := readUint32(body)
	if err != nil || gotID != wantID {
		return sftpFileAttrs{}, wrapRedactedErr(ErrProtocol, "SFTP ATTRS request ID mismatch", err)
	}
	return decodeSFTPAttrs(rest)
}

func parseNameReply(wantID uint32, pktType byte, body []byte) ([]sftpDirEntry, bool, error) {
	if pktType == sshFXPStatus {
		code, msg, err := parseStatusBody(wantID, body)
		if err != nil {
			return nil, false, err
		}
		if code == sshFXEOF {
			return nil, true, nil
		}
		return nil, false, mapSFTPStatusError("READDIR", code, msg)
	}
	if pktType != sshFXPName {
		return nil, false, wrapRedactedErr(ErrProtocol, fmt.Sprintf("expected SFTP NAME, got type %d", pktType), nil)
	}
	gotID, rest, err := readUint32(body)
	if err != nil || gotID != wantID {
		return nil, false, wrapRedactedErr(ErrProtocol, "SFTP NAME request ID mismatch", err)
	}
	count, rest, err := readUint32(rest)
	if err != nil {
		return nil, false, wrapRedactedErr(ErrProtocol, "truncated SFTP NAME count", err)
	}
	// Each SSH_FXP_NAME entry requires at least filename(4) + longname(4) + attr-flags(4) = 12 bytes.
	if uint64(count) > uint64(len(rest))/12 {
		return nil, false, wrapRedactedErr(ErrProtocol, fmt.Sprintf("invalid SFTP NAME entry count %d", count), nil)
	}
	entries := make([]sftpDirEntry, 0, count)
	for range count {
		rawName, next, err := readSFTPString(rest)
		if err != nil {
			return nil, false, wrapRedactedErr(ErrProtocol, "truncated SFTP NAME filename", err)
		}
		rawLong, next, err := readSFTPString(next)
		if err != nil {
			return nil, false, wrapRedactedErr(ErrProtocol, "truncated SFTP NAME longname", err)
		}
		attrs, next, err := decodeSFTPAttrsWithRest(next)
		if err != nil {
			return nil, false, err
		}
		entries = append(entries, sftpDirEntry{
			name:     string(rawName),
			longName: string(rawLong),
			attrs:    attrs,
		})
		rest = next
	}
	return entries, false, nil
}

func parseCloseReply(wantID uint32, pktType byte, body []byte) error {
	if pktType == sshFXPStatus {
		code, msg, sErr := parseStatusBody(wantID, body)
		if sErr != nil {
			return sErr
		}
		if code != sshFXOK {
			return mapSFTPStatusError("CLOSE", code, msg)
		}
	}
	return nil
}

func decodeSFTPAttrs(b []byte) (sftpFileAttrs, error) {
	attrs, _, err := decodeSFTPAttrsWithRest(b)
	return attrs, err
}

func decodeSFTPAttrsWithRest(b []byte) (sftpFileAttrs, []byte, error) {
	flags, rest, err := readUint32(b)
	if err != nil {
		return sftpFileAttrs{}, nil, wrapRedactedErr(ErrProtocol, "truncated SFTP ATTRS flags", err)
	}
	var out sftpFileAttrs
	if flags&sshFilexferAttrSize != 0 {
		rawSize, next, err := readUint64(rest)
		if err != nil {
			return sftpFileAttrs{}, nil, wrapRedactedErr(ErrProtocol, "truncated SFTP ATTRS size", err)
		}
		if rawSize > math.MaxInt64 {
			return sftpFileAttrs{}, nil, wrapRedactedErr(ErrProtocol, "SFTP file size exceeds int64", nil)
		}
		out.size = int64(rawSize)
		out.hasSize = true
		rest = next
	}
	if flags&sshFilexferAttrUIDGID != 0 {
		if len(rest) < 8 {
			return sftpFileAttrs{}, nil, wrapRedactedErr(ErrProtocol, "truncated SFTP ATTRS uid/gid", nil)
		}
		rest = rest[8:]
	}
	if flags&sshFilexferAttrPerms != 0 {
		perms, next, err := readUint32(rest)
		if err != nil {
			return sftpFileAttrs{}, nil, wrapRedactedErr(ErrProtocol, "truncated SFTP ATTRS permissions", err)
		}
		out.mode = perms
		out.hasMode = true
		rest = next
	}
	if flags&sshFilexferAttrACModTime != 0 {
		if len(rest) < 8 {
			return sftpFileAttrs{}, nil, wrapRedactedErr(ErrProtocol, "truncated SFTP ATTRS acmodtime", nil)
		}
		out.mtime = binary.BigEndian.Uint32(rest[4:8])
		out.hasMTime = true
		rest = rest[8:]
	}
	if flags&sshFilexferAttrExtended != 0 {
		rest, err = skipSFTPExtendedAttrs(rest)
		if err != nil {
			return sftpFileAttrs{}, nil, err
		}
	}
	return out, rest, nil
}

func skipSFTPExtendedAttrs(b []byte) ([]byte, error) {
	extCount, rest, err := readUint32(b)
	if err != nil {
		return nil, wrapRedactedErr(ErrProtocol, "truncated SFTP ATTRS extended count", err)
	}
	if uint64(extCount) > uint64(len(rest))/8 {
		return nil, wrapRedactedErr(ErrProtocol, "invalid SFTP ATTRS extended count", nil)
	}
	for range extCount {
		if _, rest, err = readSFTPString(rest); err != nil {
			return nil, wrapRedactedErr(ErrProtocol, "truncated SFTP ATTRS extended type", err)
		}
		if _, rest, err = readSFTPString(rest); err != nil {
			return nil, wrapRedactedErr(ErrProtocol, "truncated SFTP ATTRS extended data", err)
		}
	}
	return rest, nil
}

func parseReadReply(wantID uint32, pktType byte, body []byte) (data []byte, eof bool, err error) {
	if pktType == sshFXPStatus {
		code, msg, sErr := parseStatusBody(wantID, body)
		if sErr != nil {
			return nil, false, sErr
		}
		if code == sshFXEOF {
			return nil, true, nil
		}
		return nil, false, mapSFTPStatusError("READ", code, msg)
	}
	if pktType != sshFXPData {
		return nil, false, wrapRedactedErr(ErrProtocol, fmt.Sprintf("expected SFTP DATA, got type %d", pktType), nil)
	}
	gotID, rest, err := readUint32(body)
	if err != nil || gotID != wantID {
		return nil, false, wrapRedactedErr(ErrProtocol, "SFTP DATA request ID mismatch", err)
	}
	chunk, _, err := readSFTPString(rest)
	if err != nil {
		return nil, false, wrapRedactedErr(ErrProtocol, "truncated SFTP DATA payload", err)
	}
	return chunk, false, nil
}

func parseStatusBody(wantID uint32, body []byte) (code uint32, msg string, err error) {
	gotID, rest, err := readUint32(body)
	if err != nil || gotID != wantID {
		return 0, "", wrapRedactedErr(ErrProtocol, "SFTP STATUS request ID mismatch", err)
	}
	code, rest, err = readUint32(rest)
	if err != nil {
		return 0, "", wrapRedactedErr(ErrProtocol, "truncated SFTP STATUS code", err)
	}
	if len(rest) >= 4 {
		if rawMsg, _, mErr := readSFTPString(rest); mErr == nil {
			msg = string(rawMsg)
		}
	}
	return code, msg, nil
}

func mapSFTPStatusError(op string, code uint32, msg string) error {
	detail := fmt.Sprintf("SFTP %s failed (status %d: %s)", op, code, msg)
	switch code {
	case sshFXNoSuchFile:
		return wrapRedactedErr(ErrRemoteNotFound, detail, nil)
	case sshFXPermissionDenied:
		return wrapRedactedErr(ErrAuthFailed, detail, nil)
	default:
		return wrapRedactedErr(ErrProtocol, detail, nil)
	}
}

func appendSFTPString(dst, s []byte) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

func readUint32(b []byte) (uint32, []byte, error) {
	if len(b) < 4 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return binary.BigEndian.Uint32(b[:4]), b[4:], nil
}

func readUint64(b []byte) (uint64, []byte, error) {
	if len(b) < 8 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return binary.BigEndian.Uint64(b[:8]), b[8:], nil
}

func readSFTPString(b []byte) ([]byte, []byte, error) {
	n, rest, err := readUint32(b)
	if err != nil {
		return nil, nil, err
	}
	if uint64(n) > uint64(len(rest)) {
		return nil, nil, io.ErrUnexpectedEOF
	}
	return rest[:n], rest[n:], nil
}

func writeAllWriter(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
