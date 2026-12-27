package dash

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

const maxTemplateFormatWidth = 32

// ByteRange 表示 DASH MPD 中的闭区间字节范围 [Start, End]（包含两端，对应 HTTP Range: bytes=Start-End）。
// 传递给 ports.RangeFetcher.FetchRange（半开区间 [start, end)）时必须使用 ExclusiveEnd()。
type ByteRange struct {
	Start int64
	End   int64
}

// ExclusiveEnd 返回对应的半开区间右边界（End + 1），供 ports.RangeFetcher.FetchRange 使用。
func (b ByteRange) ExclusiveEnd() int64 {
	return b.End + 1
}

// parseByteRange 解析 DASH 属性中的字节范围字符串（格式 "start-end"，闭区间且 0 <= start <= end < MaxInt64）。
func parseByteRange(raw string) (*ByteRange, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	loStr, hiStr, ok := strings.Cut(s, "-")
	if !ok || loStr == "" || hiStr == "" {
		return nil, fmt.Errorf("%w: invalid byte range %q", ErrInvalidMPD, raw)
	}
	start, err := strconv.ParseInt(strings.TrimSpace(loStr), 10, 64)
	if err != nil || start < 0 {
		return nil, fmt.Errorf("%w: invalid byte range start in %q", ErrInvalidMPD, raw)
	}
	end, err := strconv.ParseInt(strings.TrimSpace(hiStr), 10, 64)
	if err != nil || end < start || end == math.MaxInt64 {
		return nil, fmt.Errorf("%w: invalid byte range end in %q", ErrInvalidMPD, raw)
	}
	return &ByteRange{Start: start, End: end}, nil
}

// templateVars 保存 MPEG-DASH SegmentTemplate 展开所需的上下文变量。
type templateVars struct {
	representationID string
	bandwidth        int64
	number           int64
	time             int64
}

// expandSegmentTemplate 依照 ISO/IEC 23009-1 §5.3.9.4.4 展开 DASH 模板字符串。
// 支持 $$、$RepresentationID$、$Bandwidth$（含可选 %0Nd）、$Number$（含可选 %0Nd）、$Time$（含可选 %0Nd）。
func expandSegmentTemplate(tmpl string, vars templateVars) (string, error) {
	if !strings.ContainsRune(tmpl, '$') {
		return tmpl, nil
	}
	var b strings.Builder
	b.Grow(len(tmpl) + 16)

	for i := 0; i < len(tmpl); {
		if tmpl[i] != '$' {
			b.WriteByte(tmpl[i])
			i++
			continue
		}
		end := strings.IndexByte(tmpl[i+1:], '$')
		if end < 0 {
			return "", fmt.Errorf("%w: unterminated '$' placeholder in template %q", ErrInvalidMPD, tmpl)
		}
		token := tmpl[i+1 : i+1+end]
		i += end + 2
		if token == "" {
			// "$$" 转义为单个字面量 '$'。
			b.WriteByte('$')
			continue
		}
		expanded, err := expandTemplateToken(token, vars)
		if err != nil {
			return "", err
		}
		b.WriteString(expanded)
	}
	return b.String(), nil
}

func expandTemplateToken(token string, vars templateVars) (string, error) {
	if token == "RepresentationID" {
		return vars.representationID, nil
	}
	name, fmtSpec, hasFmt := strings.Cut(token, "%")
	width := 0
	if hasFmt {
		w, err := parseTemplateWidthSpec(fmtSpec, token)
		if err != nil {
			return "", err
		}
		width = w
	}
	var val int64
	switch name {
	case "Number":
		val = vars.number
	case "Time":
		val = vars.time
	case "Bandwidth":
		val = vars.bandwidth
	default:
		return "", fmt.Errorf("%w: unsupported SegmentTemplate identifier $%s$", ErrInvalidMPD, token)
	}
	return formatDecimalWithWidth(val, width), nil
}

func parseTemplateWidthSpec(fmtSpec, fullToken string) (int, error) {
	if len(fmtSpec) < 1 || fmtSpec[len(fmtSpec)-1] != 'd' {
		return 0, fmt.Errorf("%w: invalid format tag in $%s$ (only %%0Nd supported)", ErrInvalidMPD, fullToken)
	}
	body := fmtSpec[:len(fmtSpec)-1]
	if body == "" {
		return 0, nil
	}
	if body[0] == '0' {
		body = body[1:]
		if body == "" {
			return 0, nil
		}
	}
	for i := range len(body) {
		if body[i] < '0' || body[i] > '9' {
			return 0, fmt.Errorf("%w: invalid format width in $%s$", ErrInvalidMPD, fullToken)
		}
	}
	w, err := strconv.Atoi(body)
	if err != nil || w < 0 || w > maxTemplateFormatWidth {
		return 0, fmt.Errorf("%w: format width out of range in $%s$", ErrInvalidMPD, fullToken)
	}
	return w, nil
}

func formatDecimalWithWidth(val int64, width int) string {
	neg := val < 0
	var digits string
	if neg {
		digits = strconv.FormatInt(-val, 10)
	} else {
		digits = strconv.FormatInt(val, 10)
	}
	if width <= len(digits) {
		if neg {
			return "-" + digits
		}
		return digits
	}
	var b strings.Builder
	b.Grow(width + 1)
	if neg {
		b.WriteByte('-')
	}
	for range width - len(digits) {
		b.WriteByte('0')
	}
	b.WriteString(digits)
	return b.String()
}
