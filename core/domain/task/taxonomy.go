package task

import (
	"cmp"
	"encoding"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/option"
)

var (
	_ encoding.TextAppender    = CategoryName{}
	_ encoding.TextMarshaler   = CategoryName{}
	_ encoding.TextUnmarshaler = (*CategoryName)(nil)
	_ encoding.TextAppender    = TagName{}
	_ encoding.TextMarshaler   = TagName{}
	_ encoding.TextUnmarshaler = (*TagName)(nil)
)

const (
	MaxCategoryNameBytes = 128
	MaxTagNameBytes      = 64
	MaxTagsPerTask       = 64
)

var (
	ErrInvalidCategoryName = errors.New("task: invalid category name")
	ErrInvalidTagName      = errors.New("task: invalid tag name")
	ErrTooManyTags         = errors.New("task: too many tags")
)

//kakera:opaque
//kakera:failclosed
type CategoryName struct {
	raw string
}

func ParseCategoryName(raw string) (CategoryName, error) {
	if raw == "" {
		return CategoryName{}, fmt.Errorf("%w: category name must not be empty", ErrInvalidCategoryName)
	}
	if !utf8.ValidString(raw) {
		return CategoryName{}, fmt.Errorf("%w: category name is not valid UTF-8", ErrInvalidCategoryName)
	}
	if len(raw) > MaxCategoryNameBytes {
		return CategoryName{}, fmt.Errorf("%w: length %d exceeds maximum %d bytes", ErrInvalidCategoryName, len(raw), MaxCategoryNameBytes)
	}
	if strings.TrimSpace(raw) != raw {
		return CategoryName{}, fmt.Errorf("%w: category name must not have leading or trailing whitespace", ErrInvalidCategoryName)
	}
	for i := range len(raw) {
		b := raw[i]
		if b < 0x20 || b == 0x7f {
			return CategoryName{}, fmt.Errorf("%w: category name contains control character at offset %d", ErrInvalidCategoryName, i)
		}
		if b == '\\' {
			return CategoryName{}, fmt.Errorf("%w: category name must not contain backslash", ErrInvalidCategoryName)
		}
	}
	if raw[0] == '/' || raw[len(raw)-1] == '/' {
		return CategoryName{}, fmt.Errorf("%w: category name must not start or end with '/'", ErrInvalidCategoryName)
	}
	for seg := range strings.SplitSeq(raw, "/") {
		if seg == "" {
			return CategoryName{}, fmt.Errorf("%w: category name must not contain empty segment", ErrInvalidCategoryName)
		}
		if seg == "." || seg == ".." {
			return CategoryName{}, fmt.Errorf("%w: category name must not contain %q segment", ErrInvalidCategoryName, seg)
		}
	}
	return CategoryName{raw: raw}, nil
}

func (c CategoryName) IsValid() bool {
	return c.raw != ""
}

func (c CategoryName) String() string {
	return c.raw
}

func (c CategoryName) Equal(other CategoryName) bool {
	return c.IsValid() && c.raw == other.raw
}

func (c CategoryName) Segments() []string {
	if !c.IsValid() {
		return nil
	}
	return strings.Split(c.raw, "/")
}

func (c CategoryName) AppendText(b []byte) ([]byte, error) {
	if !c.IsValid() {
		return b, ErrInvalidCategoryName
	}
	return append(b, c.raw...), nil
}

func (c CategoryName) MarshalText() ([]byte, error) {
	return c.AppendText(nil)
}

func (c *CategoryName) UnmarshalText(text []byte) error {
	if c == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseCategoryName(string(text))
	*c = parsed
	return err
}

//kakera:opaque
//kakera:failclosed
type TagName struct {
	raw string
}

func ParseTagName(raw string) (TagName, error) {
	if raw == "" {
		return TagName{}, fmt.Errorf("%w: tag name must not be empty", ErrInvalidTagName)
	}
	if !utf8.ValidString(raw) {
		return TagName{}, fmt.Errorf("%w: tag name is not valid UTF-8", ErrInvalidTagName)
	}
	if len(raw) > MaxTagNameBytes {
		return TagName{}, fmt.Errorf("%w: length %d exceeds maximum %d bytes", ErrInvalidTagName, len(raw), MaxTagNameBytes)
	}
	if strings.TrimSpace(raw) != raw {
		return TagName{}, fmt.Errorf("%w: tag name must not have leading or trailing whitespace", ErrInvalidTagName)
	}
	for i := range len(raw) {
		b := raw[i]
		if b < 0x20 || b == 0x7f {
			return TagName{}, fmt.Errorf("%w: tag name contains control character at offset %d", ErrInvalidTagName, i)
		}
		if b == ',' {
			return TagName{}, fmt.Errorf("%w: tag name must not contain ','", ErrInvalidTagName)
		}
	}
	return TagName{raw: raw}, nil
}

func (t TagName) IsValid() bool {
	return t.raw != ""
}

func (t TagName) String() string {
	return t.raw
}

func (t TagName) Equal(other TagName) bool {
	return t.IsValid() && t.raw == other.raw
}

func (t TagName) AppendText(b []byte) ([]byte, error) {
	if !t.IsValid() {
		return b, ErrInvalidTagName
	}
	return append(b, t.raw...), nil
}

func (t TagName) MarshalText() ([]byte, error) {
	return t.AppendText(nil)
}

func (t *TagName) UnmarshalText(text []byte) error {
	if t == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseTagName(string(text))
	*t = parsed
	return err
}

func NormalizeTagNames(tags []TagName) ([]TagName, error) {
	if len(tags) == 0 {
		return nil, nil
	}
	for i, tag := range tags {
		if !tag.IsValid() {
			return nil, fmt.Errorf("%w: invalid tag at index %d", ErrInvalidTagName, i)
		}
	}
	out := slices.Clone(tags)
	slices.SortFunc(out, func(a, b TagName) int {
		return cmp.Compare(a.raw, b.raw)
	})
	out = slices.Compact(out)
	if len(out) > MaxTagsPerTask {
		return nil, fmt.Errorf("%w: got %d tags, maximum is %d", ErrTooManyTags, len(out), MaxTagsPerTask)
	}
	return slices.Clip(out), nil
}

type Category struct {
	Name      CategoryName
	Options   option.CategoryOptionLayer
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (c Category) Validate() error {
	if !c.Name.IsValid() {
		return fmt.Errorf("%w: category name must be valid", ErrInvalidCategoryName)
	}
	if err := c.Options.ValidateCategoryScope(); err != nil {
		return fmt.Errorf("category %q options: %w", c.Name.String(), err)
	}
	return nil
}

func (c Category) Clone() Category {
	out := c
	out.Options = c.Options.Clone()
	return out
}

type TagSummary struct {
	Name      TagName
	TaskCount int
	CreatedAt time.Time
}
