package dash

import (
	"bytes"
	"io"
	"strings"
)

const webvttDedupWindowSize = 512

// WebVTTMerger 提供纯 Go 流式 WebVTT 字幕分片清洗与跨分片去重合并能力。
// 首个分片输出统一 "WEBVTT\n\n" 头（保留 STYLE/REGION 块），后续分片自动剥离 BOM、
// 重复 WEBVTT 声明与 X-TIMESTAMP-MAP，并对跨分片边界的重复 Cue 按 (timingLine, payload) 去重。
type WebVTTMerger struct {
	dst         io.Writer
	wroteHeader bool
	wroteStyles bool
	written     int64
	seenKeys    map[string]struct{}
	keyOrder    []string
}

// NewWebVTTMerger 创建写入目标 dst 的流式 WebVTT 合并器。
func NewWebVTTMerger(dst io.Writer) *WebVTTMerger {
	return &WebVTTMerger{
		dst:      dst,
		seenKeys: make(map[string]struct{}),
	}
}

// Written 返回已写入目标流的总字节数。
func (m *WebVTTMerger) Written() int64 {
	if m == nil {
		return 0
	}
	return m.written
}

// WriteSegment 清洗单个 WebVTT 分片并将未重复的字幕 Cue 增量写入目标流。
func (m *WebVTTMerger) WriteSegment(raw []byte) error {
	if m == nil || m.dst == nil {
		return nil
	}
	// 去除 UTF-8 BOM 并统一换行为 LF。
	cleaned := bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	text := strings.ReplaceAll(string(cleaned), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	blocks := splitWebVTTBlocks(text)
	if !m.wroteHeader {
		if err := m.writeString("WEBVTT\n\n"); err != nil {
			return err
		}
		m.wroteHeader = true
	}

	var styles []string
	var cues []webvttCue
	for _, blk := range blocks {
		kind, cue, keepStyle := classifyWebVTTBlock(blk)
		switch kind {
		case vttBlockStyle:
			if !m.wroteStyles && keepStyle != "" {
				styles = append(styles, keepStyle)
			}
		case vttBlockCue:
			cues = append(cues, cue)
		case vttBlockSkip:
		}
	}

	if !m.wroteStyles && len(styles) > 0 {
		for _, st := range styles {
			if err := m.writeString(st + "\n\n"); err != nil {
				return err
			}
		}
		m.wroteStyles = true
	}

	for _, cue := range cues {
		// 一旦输出任何 Cue，禁止后续分片在 Cue 之后再输出 STYLE/REGION 块（遵循 WebVTT 规范）。
		m.wroteStyles = true
		dedupKey := cue.timing + "\x00" + cue.payload
		if _, dup := m.seenKeys[dedupKey]; dup {
			continue
		}
		m.recordDedupKey(dedupKey)
		if err := m.writeString(cue.render() + "\n\n"); err != nil {
			return err
		}
	}
	return nil
}

func (m *WebVTTMerger) writeString(s string) error {
	if s == "" {
		return nil
	}
	if err := writeAll(m.dst, []byte(s)); err != nil {
		return err
	}
	m.written += int64(len(s))
	return nil
}

func (m *WebVTTMerger) recordDedupKey(key string) {
	m.seenKeys[key] = struct{}{}
	m.keyOrder = append(m.keyOrder, key)
	if len(m.keyOrder) > webvttDedupWindowSize {
		oldest := m.keyOrder[0]
		m.keyOrder = m.keyOrder[1:]
		delete(m.seenKeys, oldest)
	}
}

type vttBlockKind uint8

const (
	vttBlockSkip vttBlockKind = iota
	vttBlockStyle
	vttBlockCue
)

type webvttCue struct {
	id      string
	timing  string
	payload string
}

func (c webvttCue) render() string {
	var b strings.Builder
	if c.id != "" {
		b.WriteString(c.id)
		b.WriteByte('\n')
	}
	b.WriteString(c.timing)
	if c.payload != "" {
		b.WriteByte('\n')
		b.WriteString(c.payload)
	}
	return b.String()
}

func splitWebVTTBlocks(text string) []string {
	var blocks []string
	var cur []string
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(line) == "" {
			if len(cur) > 0 {
				blocks = append(blocks, strings.Join(cur, "\n"))
				cur = cur[:0]
			}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		blocks = append(blocks, strings.Join(cur, "\n"))
	}
	return blocks
}

func classifyWebVTTBlock(block string) (vttBlockKind, webvttCue, string) {
	lines := strings.Split(block, "\n")
	if len(lines) == 0 {
		return vttBlockSkip, webvttCue{}, ""
	}
	first := strings.TrimSpace(lines[0])
	if first == "" ||
		isWebVTTKeyword(first, "WEBVTT") ||
		isWebVTTKeyword(first, "NOTE") ||
		strings.HasPrefix(first, "X-TIMESTAMP-MAP=") ||
		strings.HasPrefix(first, "X-TIMESTAMP-MAP:") {
		return vttBlockSkip, webvttCue{}, ""
	}
	if isWebVTTKeyword(first, "STYLE") || isWebVTTKeyword(first, "REGION") {
		return vttBlockStyle, webvttCue{}, block
	}
	if strings.Contains(lines[0], "-->") {
		return vttBlockCue, webvttCue{
			timing:  strings.TrimSpace(lines[0]),
			payload: strings.Join(lines[1:], "\n"),
		}, ""
	}
	if len(lines) >= 2 && strings.Contains(lines[1], "-->") {
		return vttBlockCue, webvttCue{
			id:      strings.TrimSpace(lines[0]),
			timing:  strings.TrimSpace(lines[1]),
			payload: strings.Join(lines[2:], "\n"),
		}, ""
	}
	return vttBlockSkip, webvttCue{}, ""
}

func isWebVTTKeyword(line, kw string) bool {
	if !strings.HasPrefix(line, kw) {
		return false
	}
	if len(line) == len(kw) {
		return true
	}
	next := line[len(kw)]
	return next == ' ' || next == '\t'
}
