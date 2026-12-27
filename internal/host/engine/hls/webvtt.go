package hls

import (
	"bytes"
	"strings"
)

const defaultWebVTTDedupWindow = 4096

// WebVTTMerger 用于流式清洗并合并多个 HLS WebVTT 字幕分片。
// 首个分片输出统一 WEBVTT 文件头并保留 STYLE/REGION 块，自动剥离各分片的 UTF-8 BOM、
// 重复 WEBVTT 头及 X-TIMESTAMP-MAP，并对跨分片边界的 Cue 按 (timingLine, payload) 去重。
type WebVTTMerger struct {
	headerWritten bool
	cueWritten    bool
	seenBlocks    map[string]struct{}
	recentOrder   []string
	recentSet     map[string]struct{}
	maxDedup      int
}

// NewWebVTTMerger 创建带默认滑动去重窗口的流式 WebVTT 合并器。
func NewWebVTTMerger() *WebVTTMerger {
	return &WebVTTMerger{
		seenBlocks: make(map[string]struct{}),
		recentSet:  make(map[string]struct{}),
		maxDedup:   defaultWebVTTDedupWindow,
	}
}

// HeaderWritten 返回是否已经输出过 WEBVTT 文件头。
func (m *WebVTTMerger) HeaderWritten() bool {
	return m != nil && m.headerWritten
}

// SetHeaderWritten 供直播断点续录恢复文件头状态，避免在文件中间重复写入 WEBVTT 头。
func (m *WebVTTMerger) SetHeaderWritten(written bool) {
	if m == nil {
		return
	}
	m.headerWritten = written
	if written {
		m.cueWritten = true
	}
}

// MergeSegment 清洗单个 WebVTT 分片并返回应追加写入最终字幕文件的增量字节。
func (m *WebVTTMerger) MergeSegment(raw []byte) []byte {
	if m == nil {
		return nil
	}
	cleaned := normalizeWebVTTText(raw)
	blocks := splitWebVTTBlocks(cleaned)
	if len(blocks) == 0 {
		return nil
	}

	var out bytes.Buffer
	for idx, block := range blocks {
		m.processBlock(&out, idx == 0, block)
	}
	if out.Len() == 0 {
		return nil
	}
	return out.Bytes()
}

// Finalize 在所有分片合并结束后调用；若全程未输出过文件头则补齐空 WEBVTT 文件头。
func (m *WebVTTMerger) Finalize() []byte {
	if m == nil || m.headerWritten {
		return nil
	}
	m.headerWritten = true
	return []byte("WEBVTT\n\n")
}

func (m *WebVTTMerger) processBlock(out *bytes.Buffer, isFirstBlock bool, lines []string) {
	if len(lines) == 0 {
		return
	}
	first := strings.TrimSpace(lines[0])
	if isFirstBlock && isWebVTTHeaderLine(first) {
		m.ensureHeader(out)
		return
	}
	if strings.HasPrefix(first, "X-TIMESTAMP-MAP") {
		return
	}
	if first == "NOTE" || strings.HasPrefix(first, "NOTE ") || strings.HasPrefix(first, "NOTE\t") {
		return
	}
	if first == "STYLE" || first == "REGION" {
		m.processHeaderBlock(out, lines)
		return
	}
	m.processCueBlock(out, lines)
}

func (m *WebVTTMerger) ensureHeader(out *bytes.Buffer) {
	if m.headerWritten {
		return
	}
	out.WriteString("WEBVTT\n\n")
	m.headerWritten = true
}

func (m *WebVTTMerger) processHeaderBlock(out *bytes.Buffer, lines []string) {
	// WebVTT 规范要求 STYLE/REGION 必须出现在所有 Cue 之前；已输出 Cue 后出现的重复样式块直接忽略。
	if m.cueWritten {
		return
	}
	filtered := stripTimestampMapLines(lines)
	if len(filtered) <= 1 {
		return
	}
	text := strings.Join(filtered, "\n")
	if _, dup := m.seenBlocks[text]; dup {
		return
	}
	m.seenBlocks[text] = struct{}{}
	m.ensureHeader(out)
	out.WriteString(text)
	out.WriteString("\n\n")
}

func (m *WebVTTMerger) processCueBlock(out *bytes.Buffer, lines []string) {
	filtered := stripTimestampMapLines(lines)
	timingIdx := findCueTimingLine(filtered)
	if timingIdx < 0 {
		return
	}
	timingLine := strings.TrimSpace(filtered[timingIdx])
	payloadLines := filtered[timingIdx+1:]
	payload := strings.Join(payloadLines, "\n")
	dedupKey := timingLine + "\x00" + payload

	if m.isDuplicateCue(dedupKey) {
		return
	}
	m.recordCueKey(dedupKey)
	m.ensureHeader(out)
	m.cueWritten = true

	if timingIdx == 1 {
		cueID := strings.TrimSpace(filtered[0])
		if cueID != "" {
			out.WriteString(cueID)
			out.WriteByte('\n')
		}
	}
	out.WriteString(timingLine)
	if len(payloadLines) > 0 {
		out.WriteByte('\n')
		out.WriteString(payload)
	}
	out.WriteString("\n\n")
}

func (m *WebVTTMerger) isDuplicateCue(key string) bool {
	_, ok := m.recentSet[key]
	return ok
}

func (m *WebVTTMerger) recordCueKey(key string) {
	if m.maxDedup <= 0 {
		m.maxDedup = defaultWebVTTDedupWindow
	}
	m.recentSet[key] = struct{}{}
	m.recentOrder = append(m.recentOrder, key)
	if len(m.recentOrder) > m.maxDedup {
		evict := m.recentOrder[0]
		m.recentOrder = m.recentOrder[1:]
		delete(m.recentSet, evict)
	}
}

func normalizeWebVTTText(raw []byte) string {
	noBOM := trimUTF8BOM(raw)
	text := strings.ReplaceAll(string(noBOM), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return text
}

func splitWebVTTBlocks(text string) [][]string {
	rawLines := strings.Split(text, "\n")
	var blocks [][]string
	var cur []string
	for _, line := range rawLines {
		if strings.TrimSpace(line) == "" {
			if len(cur) > 0 {
				blocks = append(blocks, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		blocks = append(blocks, cur)
	}
	return blocks
}

func isWebVTTHeaderLine(line string) bool {
	if line == "WEBVTT" {
		return true
	}
	return strings.HasPrefix(line, "WEBVTT ") || strings.HasPrefix(line, "WEBVTT\t")
}

func stripTimestampMapLines(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "X-TIMESTAMP-MAP") {
			continue
		}
		out = append(out, l)
	}
	return out
}

func findCueTimingLine(lines []string) int {
	if len(lines) == 0 {
		return -1
	}
	if strings.Contains(lines[0], "-->") {
		return 0
	}
	if len(lines) >= 2 && strings.Contains(lines[1], "-->") {
		return 1
	}
	return -1
}

// isWebVTTPlaylist 判断指定轨道是否为应经由 WebVTTMerger 合并的字幕轨道。
func isWebVTTPlaylist(kind trackKind, pl *Playlist) bool {
	if kind != trackKindSubtitle || pl == nil {
		return false
	}
	if firstSegmentExtMatches(pl, ".vtt", ".webvtt") {
		return true
	}
	if pl.HasMap() || firstSegmentExtMatches(pl, ".ttml", ".xml", ".m4s", ".mp4") {
		return false
	}
	return true
}
