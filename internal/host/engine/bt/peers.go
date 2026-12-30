package bt

import (
	"encoding/hex"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	pp "github.com/anacrolix/torrent/peer_protocol"

	"github.com/wentf9/kakera/core/ports"
)

type peerState struct {
	amChoking     bool
	peerChoking   bool
	lastReadBytes int64
	lastSentBytes int64
	dlEWMA        *ewmaMeter
	ulEWMA        *ewmaMeter
}

type peerTracker struct {
	mu     sync.RWMutex
	states map[*torrent.PeerConn]*peerState
}

func newPeerTracker() *peerTracker {
	return &peerTracker{
		states: make(map[*torrent.PeerConn]*peerState),
	}
}

func (pt *peerTracker) callbacks() torrent.Callbacks {
	return torrent.Callbacks{
		PeerConnAdded: []func(*torrent.PeerConn){
			pt.onPeerAdded,
		},
		ReadMessage:    pt.onReadMessage,
		PeerConnClosed: pt.onPeerClosed,
	}
}

func (pt *peerTracker) callbacksWithAntiLeech(guard *antiLeechGuard) torrent.Callbacks {
	if !guard.IsValid() {
		return pt.callbacks()
	}
	return torrent.Callbacks{
		PeerConnAdded: []func(*torrent.PeerConn){
			pt.onPeerAdded,
			guard.onPeerAdded,
		},
		ReadExtendedHandshake: func(pc *torrent.PeerConn, msg *pp.ExtendedHandshakeMessage) {
			guard.onReadExtendedHandshake(pc, msg)
		},
		ReadMessage: func(pc *torrent.PeerConn, msg *pp.Message) {
			pt.onReadMessage(pc, msg)
			guard.onReadMessage(pc, msg)
		},
		PeerConnClosed: func(pc *torrent.PeerConn) {
			pt.onPeerClosed(pc)
			guard.onPeerClosed(pc)
		},
	}
}

func (pt *peerTracker) onPeerAdded(pc *torrent.PeerConn) {
	if pt == nil || pc == nil {
		return
	}
	pt.mu.Lock()
	pt.states[pc] = &peerState{amChoking: true, peerChoking: true}
	pt.mu.Unlock()
}

func (pt *peerTracker) onReadMessage(pc *torrent.PeerConn, msg *pp.Message) {
	if pt == nil || pc == nil || msg == nil {
		return
	}
	switch msg.Type {
	case pp.Choke, pp.Unchoke, pp.Request:
	default:
		return
	}
	pt.mu.Lock()
	st, ok := pt.states[pc]
	if !ok {
		st = &peerState{amChoking: true, peerChoking: true}
		pt.states[pc] = st
	}
	switch msg.Type {
	case pp.Choke:
		st.peerChoking = true
	case pp.Unchoke:
		st.peerChoking = false
	case pp.Request:
		// BEP-3: peers only send Request while unchoked (anacrolix/torrent lacks an outgoing WriteMessage hook).
		st.amChoking = false
	}
	pt.mu.Unlock()
}

func (pt *peerTracker) onPeerClosed(pc *torrent.PeerConn) {
	if pt == nil || pc == nil {
		return
	}
	pt.mu.Lock()
	delete(pt.states, pc)
	pt.mu.Unlock()
}

// sampleTorrentPeers updates per-peer EWMA download/upload meters from cumulative ConnStats counters
// outside Client._mu -> pt.mu lock cycles so Peers() immediately reports real-time rates even on first open.
func (pt *peerTracker) sampleTorrentPeers(tor *torrent.Torrent, now time.Time, downloading bool) {
	if pt == nil || tor == nil || now.IsZero() {
		return
	}
	conns := tor.PeerConns()
	if len(conns) == 0 {
		return
	}
	for _, pc := range conns {
		if pc == nil {
			continue
		}
		st := pc.Stats()
		pt.samplePeer(pc, st, now, downloading)
	}
}

func (pt *peerTracker) samplePeer(
	pc *torrent.PeerConn,
	st torrent.PeerStats,
	now time.Time,
	downloading bool,
) (amChoking, peerChoking bool, dlSpeed, ulSpeed int64) {
	amChoking = true
	peerChoking = true
	readBytes := max(st.BytesReadUsefulData.Int64(), 0)
	sentBytes := max(st.BytesWrittenData.Int64(), 0)

	if pt != nil && pc != nil {
		pt.mu.Lock()
		// Never re-insert an absent PeerConn here: onPeerClosed may have already removed it
		// between tor.PeerConns() and acquiring pt.mu.
		if ps, ok := pt.states[pc]; ok {
			amChoking = ps.amChoking
			peerChoking = ps.peerChoking
			if !now.IsZero() {
				dlSpeed, ulSpeed = updatePeerRateStateLocked(ps, readBytes, sentBytes, now, downloading)
			}
		}
		pt.mu.Unlock()
	}
	if ulSpeed > 0 || sentBytes > 0 {
		amChoking = false
	}
	return amChoking, peerChoking, dlSpeed, ulSpeed
}

func updatePeerRateStateLocked(
	ps *peerState,
	readBytes, sentBytes int64,
	now time.Time,
	downloading bool,
) (dlSpeed, ulSpeed int64) {
	if !downloading {
		if readBytes > ps.lastReadBytes {
			ps.lastReadBytes = readBytes
		}
		if ps.dlEWMA != nil {
			ps.dlEWMA.Reset()
		}
		dlSpeed = 0
	} else {
		if delta := readBytes - ps.lastReadBytes; delta > 0 {
			if ps.dlEWMA == nil {
				ps.dlEWMA = newEWMAMeterAt(now, defaultSpeedWindow)
			}
			ps.dlEWMA.AddAt(now, delta)
			ps.lastReadBytes = readBytes
		}
		if ps.dlEWMA != nil {
			dlSpeed = max(ps.dlEWMA.RateAt(now), 0)
		}
	}

	if delta := sentBytes - ps.lastSentBytes; delta > 0 {
		if ps.ulEWMA == nil {
			ps.ulEWMA = newEWMAMeterAt(now, defaultSpeedWindow)
		}
		ps.ulEWMA.AddAt(now, delta)
		ps.lastSentBytes = sentBytes
	}
	if ps.ulEWMA != nil {
		ulSpeed = max(ps.ulEWMA.RateAt(now), 0)
	}
	return dlSpeed, ulSpeed
}

func collectPeers(tor *torrent.Torrent, pt *peerTracker, now time.Time, downloading bool) []ports.PeerInfo {
	if tor == nil {
		return []ports.PeerInfo{}
	}
	conns := tor.PeerConns()
	if len(conns) == 0 {
		return []ports.PeerInfo{}
	}
	numPieces := 0
	if tor.Info() != nil {
		numPieces = tor.NumPieces()
	}

	out := make([]ports.PeerInfo, 0, len(conns))
	for _, pc := range conns {
		if pc == nil {
			continue
		}
		st := pc.Stats()
		ip, port := splitPeerAddr(pc.RemoteAddr)
		amChoking, peerChoking, dlSpeed, ulSpeed := pt.samplePeer(pc, st, now, downloading)
		seeder := numPieces > 0 && st.RemotePieceCount >= numPieces

		var bfHex string
		if numPieces > 0 {
			if pieces := pc.PeerPieces(); pieces != nil {
				bfHex = encodeBitfieldHex(numPieces, func(i int) bool {
					return pieces.ContainsInt(i)
				})
			}
		}

		out = append(out, ports.PeerInfo{
			PeerID:        percentEncodePeerID(pc.PeerID),
			IP:            ip,
			Port:          port,
			Bitfield:      bfHex,
			AmChoking:     amChoking,
			PeerChoking:   peerChoking,
			Seeder:        seeder,
			DownloadSpeed: dlSpeed,
			UploadSpeed:   ulSpeed,
		})
	}
	return out
}

func splitPeerAddr(addr torrent.PeerRemoteAddr) (string, int) {
	if addr == nil {
		return "", 0
	}
	raw := addr.String()
	host, portStr, err := net.SplitHostPort(raw)
	if err != nil {
		return raw, 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 {
		return host, 0
	}
	return host, port
}

func buildBitfieldFromMask(complete []bool) []byte {
	return buildBitfieldBytes(len(complete), func(i int) bool {
		return complete[i]
	})
}

func buildBitfieldBytes(numPieces int, hasPiece func(int) bool) []byte {
	if numPieces <= 0 {
		return nil
	}
	buf := make([]byte, (numPieces+7)/8)
	for i := range numPieces {
		if hasPiece(i) {
			buf[i/8] |= 1 << (7 - uint(i%8))
		}
	}
	return buf
}

func encodeBitfieldHex(numPieces int, hasPiece func(int) bool) string {
	buf := buildBitfieldBytes(numPieces, hasPiece)
	if len(buf) == 0 {
		return ""
	}
	return hex.EncodeToString(buf)
}

const upperHexDigits = "0123456789ABCDEF"

func percentEncodePeerID(raw [20]byte) string {
	var buf [len(raw) * 3]byte
	n := 0
	for _, b := range raw {
		if isUnreservedPeerIDByte(b) {
			buf[n] = b
			n++
			continue
		}
		buf[n] = '%'
		buf[n+1] = upperHexDigits[b>>4]
		buf[n+2] = upperHexDigits[b&0x0F]
		n += 3
	}
	return string(buf[:n])
}

func isUnreservedPeerIDByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '-' || b == '.' || b == '_' || b == '~'
}
