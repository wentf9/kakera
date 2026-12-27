package bt

import (
	"encoding/hex"
	"net"
	"strconv"
	"sync"

	"github.com/anacrolix/torrent"
	pp "github.com/anacrolix/torrent/peer_protocol"

	"github.com/wentf9/kakera/core/ports"
)

type peerChokeState struct {
	amChoking   bool
	peerChoking bool
}

type peerTracker struct {
	mu     sync.RWMutex
	states map[*torrent.PeerConn]peerChokeState
}

func newPeerTracker() *peerTracker {
	return &peerTracker{
		states: make(map[*torrent.PeerConn]peerChokeState),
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
	pt.states[pc] = peerChokeState{amChoking: true, peerChoking: true}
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
		st = peerChokeState{amChoking: true, peerChoking: true}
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
	pt.states[pc] = st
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

func (pt *peerTracker) chokeState(pc *torrent.PeerConn, st torrent.PeerStats) (amChoking, peerChoking bool) {
	amChoking = true
	peerChoking = true
	if pt != nil && pc != nil {
		pt.mu.RLock()
		if recorded, ok := pt.states[pc]; ok {
			amChoking = recorded.amChoking
			peerChoking = recorded.peerChoking
		}
		pt.mu.RUnlock()
	}
	if st.LastWriteUploadRate > 0 || st.BytesWrittenData.Int64() > 0 {
		amChoking = false
	}
	return amChoking, peerChoking
}

func collectPeers(tor *torrent.Torrent, pt *peerTracker, downloading bool) []ports.PeerInfo {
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
		amChoking, peerChoking := pt.chokeState(pc, st)
		seeder := numPieces > 0 && st.RemotePieceCount >= numPieces

		var bfHex string
		if numPieces > 0 {
			if pieces := pc.PeerPieces(); pieces != nil {
				bfHex = encodeBitfieldHex(numPieces, func(i int) bool {
					return pieces.ContainsInt(i)
				})
			}
		}

		dlSpeed := max(int64(st.DownloadRate), 0)
		if !downloading {
			dlSpeed = 0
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
			UploadSpeed:   max(int64(st.LastWriteUploadRate), 0),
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
