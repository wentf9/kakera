package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/internal/entry/cli"
)

type detailPeersLayout struct {
	colAddr   int
	colClient int
	colProg   int
	colFlags  int
	colDL     int
	colUL     int
}

func computeDetailPeersLayout(totalWidth int) detailPeersLayout {
	const fixedGaps = 5
	lay := detailPeersLayout{
		colAddr:  26,
		colProg:  6,
		colFlags: 5,
		colDL:    12,
		colUL:    12,
	}
	if totalWidth < 100 {
		lay = detailPeersLayout{
			colAddr:  21,
			colProg:  6,
			colFlags: 5,
			colDL:    11,
			colUL:    11,
		}
	}
	fixed := lay.colAddr + lay.colProg + lay.colFlags + lay.colDL + lay.colUL + fixedGaps
	lay.colClient = max(totalWidth-fixed, 10)
	return lay
}

func (m Model) renderDetailPeers(pal tuiPalette, width int) string {
	if !isBTTask(m.detail.task) {
		return "  " + m.styler.Muted("Peers view is only available for BitTorrent tasks")
	}

	lay := computeDetailPeersLayout(width)
	seeders := 0
	var totalDL, totalUL int64
	for _, p := range m.detail.peers {
		if p.Seeder {
			seeders++
		}
		totalDL += max(p.DownloadSpeed, 0)
		totalUL += max(p.UploadSpeed, 0)
	}

	summary := fmt.Sprintf("Peers: %d (Seeders: %d)  DL %s  UL %s",
		len(m.detail.peers), seeders, cli.FormatSpeed(totalDL), cli.FormatSpeed(totalUL))
	rows := []string{truncateText(summary, width)}

	if m.detail.peersErr != "" {
		hint := truncateText("Peers unavailable: "+m.detail.peersErr, width)
		rows = append(rows, m.styler.Warn(hint))
	}

	headerLine := padVisibleRight("ADDRESS", lay.colAddr) + " " +
		padVisibleRight("CLIENT", lay.colClient) + " " +
		padVisibleLeft("PROG", lay.colProg) + " " +
		padVisibleRight("FLAGS", lay.colFlags) + " " +
		padVisibleLeft("DL", lay.colDL) + " " +
		padVisibleLeft("UL", lay.colUL)
	rows = append(rows, pal.tableHeader.Render(headerLine))

	if len(m.detail.peers) == 0 {
		if m.detail.peersErr == "" {
			empty := "Loading peers..."
			if m.detail.peersLoaded {
				empty = "No connected peers"
			}
			rows = append(rows, "  "+m.styler.Muted(empty))
		}
		return strings.Join(rows, "\n")
	}

	sorted := sortPeersDeterministic(m.detail.peers)
	visible := max(m.detailBodyRows()-len(rows), 1)
	start := min(max(m.detail.scrollTop, 0), len(sorted)-1)
	end := min(start+visible, len(sorted))

	for i := start; i < end; i++ {
		p := sorted[i]
		addr := truncateText(sanitizeDisplayText(formatPeerAddr(p.IP, p.Port), m.token), lay.colAddr)
		client := truncateText(formatPeerClient(p.PeerID, m.token), lay.colClient)
		prog := fmt.Sprintf("%5.1f%%", calcPeerProgress(p, m.detail.task.Progress.NumPieces))
		flags := formatPeerFlags(p)
		dl := truncateText(cli.FormatSpeed(max(p.DownloadSpeed, 0)), lay.colDL)
		ul := truncateText(cli.FormatSpeed(max(p.UploadSpeed, 0)), lay.colUL)

		line := padVisibleRight(addr, lay.colAddr) + " " +
			padVisibleRight(client, lay.colClient) + " " +
			padVisibleLeft(prog, lay.colProg) + " " +
			padVisibleRight(flags, lay.colFlags) + " " +
			padVisibleLeft(dl, lay.colDL) + " " +
			padVisibleLeft(ul, lay.colUL)
		rows = append(rows, pal.normalRow.Render(line))
	}
	return strings.Join(rows, "\n")
}

func sortPeersDeterministic(peers []cli.TaskPeerDTO) []cli.TaskPeerDTO {
	out := slices.Clone(peers)
	slices.SortFunc(out, func(a, b cli.TaskPeerDTO) int {
		aRate := max(a.DownloadSpeed, 0) + max(a.UploadSpeed, 0)
		bRate := max(b.DownloadSpeed, 0) + max(b.UploadSpeed, 0)
		if aRate != bRate {
			if aRate > bRate {
				return -1
			}
			return 1
		}
		if c := strings.Compare(formatPeerAddr(a.IP, a.Port), formatPeerAddr(b.IP, b.Port)); c != 0 {
			return c
		}
		return strings.Compare(a.PeerID, b.PeerID)
	})
	return out
}

func formatPeerAddr(ip string, port int) string {
	host := strings.TrimSpace(ip)
	if host == "" {
		return "--"
	}
	if port <= 0 {
		return host
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return fmt.Sprintf("[%s]:%d", host, port)
	}
	return fmt.Sprintf("%s:%d", host, port)
}

func formatPeerFlags(p cli.TaskPeerDTO) string {
	var b [3]byte
	b[0] = '-'
	if p.Seeder {
		b[0] = 'S'
	}
	b[1] = '-'
	if p.PeerChoking {
		b[1] = 'C'
	}
	b[2] = '-'
	if p.AmChoking {
		b[2] = 'c'
	}
	return string(b[:])
}

func formatPeerClient(peerID, token string) string {
	if peerID == "" {
		return "--"
	}
	raw := decodePeerIDBytes(peerID)
	if len(raw) == 0 {
		return "--"
	}
	if len(raw) >= 8 && raw[0] == '-' && raw[7] == '-' {
		code := string(raw[1:3])
		ver := string(raw[3:7])
		if isAlnumASCII(ver) {
			if name := lookupAzureusClient(code); name != "" {
				return sanitizeDisplayText(fmt.Sprintf("%s (%s%s)", name, code, ver), token)
			}
			if isAlphaASCII(code) {
				return sanitizeDisplayText(fmt.Sprintf("-%s%s-", code, ver), token)
			}
		}
	}
	if printable := extractPrintablePeerID(raw); printable != "" {
		return sanitizeDisplayText(printable, token)
	}
	limit := min(len(raw), 8)
	var hexBuf strings.Builder
	for _, b := range raw[:limit] {
		fmt.Fprintf(&hexBuf, "%02x", b)
	}
	if len(raw) > limit {
		hexBuf.WriteString("...")
	}
	return sanitizeDisplayText(hexBuf.String(), token)
}

func decodePeerIDBytes(raw string) []byte {
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' && i+2 < len(raw) {
			hi, okHi := hexNibble(raw[i+1])
			lo, okLo := hexNibble(raw[i+2])
			if okHi && okLo {
				out = append(out, (hi<<4)|lo)
				i += 2
				continue
			}
		}
		out = append(out, raw[i])
	}
	return out
}

func lookupAzureusClient(code string) string {
	switch code {
	case "AG":
		return "Ares"
	case "AR":
		return "aria2"
	case "AZ":
		return "Azureus/Vuze"
	case "BC":
		return "BitComet"
	case "BT":
		return "BitTorrent"
	case "DE":
		return "Deluge"
	case "FD":
		return "FDM"
	case "KK":
		return "Kakera"
	case "KT":
		return "KTorrent"
	case "LT":
		return "libtorrent"
	case "lt":
		return "libTorrent"
	case "qB":
		return "qBittorrent"
	case "RT":
		return "rTorrent"
	case "SD":
		return "Thunder"
	case "TR":
		return "Transmission"
	case "UT":
		return "uTorrent"
	case "XL":
		return "Xunlei"
	default:
		return ""
	}
}

func extractPrintablePeerID(raw []byte) string {
	var prefix strings.Builder
	for _, b := range raw {
		if b >= 0x20 && b <= 0x7e {
			prefix.WriteByte(b)
		} else {
			break
		}
	}
	if prefix.Len() >= 4 {
		return truncateText(prefix.String(), 20)
	}
	var all strings.Builder
	for _, b := range raw {
		if b >= 0x20 && b <= 0x7e {
			all.WriteByte(b)
		}
	}
	if all.Len() >= 4 {
		return truncateText(all.String(), 20)
	}
	return ""
}

func isAlphaASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isUpper := c >= 'A' && c <= 'Z'
		if !isLower && !isUpper {
			return false
		}
	}
	return true
}

func isAlnumASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !isDigit && !isAlpha {
			return false
		}
	}
	return true
}
