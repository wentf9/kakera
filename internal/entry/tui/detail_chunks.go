package tui

import (
	"fmt"
	"strings"

	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
)

type hexBitfield struct {
	nibbles []byte
	valid   bool
}

func hexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func decodeHexBitfield(hexStr string, maxPieces int) hexBitfield {
	trimmed := strings.TrimSpace(hexStr)
	if trimmed == "" {
		return hexBitfield{valid: false}
	}
	limit := len(trimmed)
	if maxPieces > 0 {
		needed := (maxPieces-1)/4 + 1
		if needed < limit {
			limit = needed
		}
	}
	nibbles := make([]byte, limit)
	for i := 0; i < len(trimmed); i++ {
		v, ok := hexNibble(trimmed[i])
		if !ok {
			return hexBitfield{valid: false}
		}
		if i < limit {
			nibbles[i] = v
		}
	}
	return hexBitfield{nibbles: nibbles, valid: true}
}

func (b hexBitfield) bitAt(idx int) bool {
	if idx < 0 {
		return false
	}
	nibbleIdx := idx >> 2
	if nibbleIdx >= len(b.nibbles) {
		return false
	}
	shift := uint(3 - (idx & 3))
	return ((b.nibbles[nibbleIdx] >> shift) & 1) == 1
}

func (b hexBitfield) countRange(start, end int) int {
	if !b.valid || end <= start || start < 0 {
		return 0
	}
	maxAvail := len(b.nibbles) * 4
	if start >= maxAvail {
		return 0
	}
	limit := min(end, maxAvail)
	done := 0
	for i := start; i < limit; i++ {
		if b.bitAt(i) {
			done++
		}
	}
	return done
}

func calcPeerProgress(p cli.TaskPeerDTO, numPieces int) float64 {
	trimmed := strings.TrimSpace(p.Bitfield)
	if trimmed == "" {
		if p.Seeder {
			return 100.0
		}
		return 0.0
	}
	total := numPieces
	if total <= 0 {
		total = len(trimmed) * 4
	}
	if total <= 0 {
		return 0.0
	}
	bf := decodeHexBitfield(trimmed, total)
	if !bf.valid {
		if p.Seeder {
			return 100.0
		}
		return 0.0
	}
	done := bf.countRange(0, total)
	if done == 0 && p.Seeder {
		return 100.0
	}
	return min(100.0, float64(done)*100.0/float64(total))
}

func (m Model) renderDetailChunks(width int) string {
	lines := m.buildChunkLines(width, m.detailBodyRows())
	return sliceVisibleLines(lines, m.detail.scrollTop, m.detailBodyRows())
}

func (m Model) buildChunkLines(width, bodyRows int) []string {
	t := m.detail.task
	bf := decodeHexBitfield(t.Progress.Bitfield, t.Progress.NumPieces)
	hasGrid := t.Progress.NumPieces > 0 && bf.valid && len(bf.nibbles) > 0

	var lines []string
	if hasGrid {
		lines = append(lines, buildBitfieldGridLines(t, bf, m.styler, width, bodyRows)...)
	} else {
		lines = append(lines, buildChunkFallbackLines(t, m.styler, width)...)
	}

	if len(t.Progress.Segments) > 0 {
		lines = append(lines, "")
		lines = append(lines, m.styler.Bold(fmt.Sprintf("Durable Byte Segments (%d):", len(t.Progress.Segments))))
		for _, seg := range t.Progress.Segments {
			segLen := max(seg.End-seg.Start, 0)
			entry := fmt.Sprintf("  [%s - %s) (%s)",
				cli.FormatBytes(seg.Start), cli.FormatBytes(seg.End), cli.FormatBytes(segLen))
			lines = append(lines, truncateText(entry, width))
		}
	}
	return lines
}

func buildChunkFallbackLines(t cli.TaskDTO, styler termstyle.Styler, width int) []string {
	pct := cli.CalcPercent(t.Progress.CompletedLength, t.Progress.TotalLength)
	barWidth := min(max(width-36, 10), 24)
	summary := fmt.Sprintf("  %s %5.1f%% (%s / %s)",
		styler.ProgressBar(pct, barWidth), pct,
		cli.FormatBytes(t.Progress.CompletedLength), cli.FormatBytes(t.Progress.TotalLength))
	return []string{
		summary,
		"  " + styler.Muted("No chunk bitfield available yet"),
	}
}

func buildBitfieldGridLines(
	t cli.TaskDTO,
	bf hexBitfield,
	styler termstyle.Styler,
	width, bodyRows int,
) []string {
	numPieces := t.Progress.NumPieces
	done := bf.countRange(0, numPieces)
	pct := float64(done) * 100.0 / float64(numPieces)
	summary := fmt.Sprintf("Pieces: %d / %d (%.1f%%)", done, numPieces, pct)
	if t.Progress.PieceLength > 0 {
		summary += " · Piece Size: " + cli.FormatBytes(t.Progress.PieceLength)
	}

	legend := styler.Accent("█") + " done  " +
		styler.Info("▓") + " >=50%  " +
		styler.Warn("▒") + " >0%  " +
		styler.Muted("░") + " missing"

	lines := []string{
		truncateText(summary, width),
		legend,
	}

	cols := min(max(width-10, 16), 64)
	maxRows := min(max(bodyRows-6, 4), 16)
	capacity := cols * maxRows

	if numPieces <= capacity {
		return append(lines, buildExactBitfieldRows(bf, numPieces, cols, styler)...)
	}

	piecesPerCell := max((numPieces+capacity-1)/capacity, 1)
	scaleNotice := fmt.Sprintf("Scale: ~%d pieces/cell (downsampled from %d pieces)", piecesPerCell, numPieces)
	lines = append(lines, styler.Muted(truncateText(scaleNotice, width)))
	return append(lines, buildDownsampledBitfieldRows(bf, numPieces, cols, maxRows, styler)...)
}

func buildExactBitfieldRows(bf hexBitfield, numPieces, cols int, styler termstyle.Styler) []string {
	rowCount := (numPieces + cols - 1) / cols
	rows := make([]string, 0, rowCount)
	cells := make([]rune, 0, cols)
	for row := 0; row < rowCount; row++ {
		start := row * cols
		end := min(start+cols, numPieces)
		cells = cells[:0]
		for i := start; i < end; i++ {
			if bf.bitAt(i) {
				cells = append(cells, '█')
			} else {
				cells = append(cells, '░')
			}
		}
		prefix := styler.Muted(fmt.Sprintf("%04d: ", start))
		rows = append(rows, prefix+styleChunkRunes(cells, styler))
	}
	return rows
}

func buildDownsampledBitfieldRows(
	bf hexBitfield,
	numPieces, cols, maxRows int,
	styler termstyle.Styler,
) []string {
	totalCells := cols * maxRows
	rows := make([]string, 0, maxRows)
	cells := make([]rune, 0, cols)
	for row := 0; row < maxRows; row++ {
		cells = cells[:0]
		for col := 0; col < cols; col++ {
			cellIdx := row*cols + col
			start := int(int64(cellIdx) * int64(numPieces) / int64(totalCells))
			end := int(int64(cellIdx+1) * int64(numPieces) / int64(totalCells))
			span := max(end-start, 1)
			done := bf.countRange(start, max(end, start+1))
			cells = append(cells, densityGlyph(done, span))
		}
		prefix := styler.Muted(fmt.Sprintf("%3d%%: ", row*100/maxRows))
		rows = append(rows, prefix+styleChunkRunes(cells, styler))
	}
	return rows
}

func densityGlyph(done, span int) rune {
	switch {
	case done >= span:
		return '█'
	case done*2 >= span:
		return '▓'
	case done > 0:
		return '▒'
	default:
		return '░'
	}
}

func styleChunkRunes(cells []rune, styler termstyle.Styler) string {
	if !styler.Enabled() {
		return string(cells)
	}
	var out strings.Builder
	for i := 0; i < len(cells); {
		ch := cells[i]
		j := i + 1
		for j < len(cells) && cells[j] == ch {
			j++
		}
		run := string(cells[i:j])
		switch ch {
		case '█':
			out.WriteString(styler.Accent(run))
		case '▓':
			out.WriteString(styler.Info(run))
		case '▒':
			out.WriteString(styler.Warn(run))
		default:
			out.WriteString(styler.Muted(run))
		}
		i = j
	}
	return out.String()
}
