package cli

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
)

type optAutomationIdentFlag struct {
	dst   *algebraic.Option[string]
	field string
}

func (f *optAutomationIdentFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optAutomationIdentFlag) Set(raw string) error {
	if err := validateCLIAutomationIdent(raw, f.field); err != nil {
		return err
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

type optWatchStatusFlag struct {
	dst *algebraic.Option[string]
}

func (f *optWatchStatusFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optWatchStatusFlag) Set(raw string) error {
	st, err := validateCLIWatchHistoryStatus(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(st)
	return nil
}

type optRSSItemStatusFlag struct {
	dst *algebraic.Option[string]
}

func (f *optRSSItemStatusFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optRSSItemStatusFlag) Set(raw string) error {
	st, err := validateCLIRSSItemStatus(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(st)
	return nil
}

type optAutomationTrimmedNameFlag struct {
	dst   *algebraic.Option[string]
	field string
}

func (f *optAutomationTrimmedNameFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optAutomationTrimmedNameFlag) Set(raw string) error {
	if err := validateCLIRequiredTrimmedName(raw, f.field); err != nil {
		return err
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

type optRSSURLFlag struct {
	dst         *algebraic.Option[string]
	deferredErr *error
}

func (f *optRSSURLFlag) String() string { return "" }

func (f *optRSSURLFlag) Set(raw string) error {
	if err := validateCLIRSSFeedURL(raw); err != nil {
		setDeferredFlagErr(f.deferredErr, fmt.Errorf("%w: %s", ErrInvalidFlag, err.Error()))
		return nil
	}
	if hasDeferredErr(f.deferredErr) {
		return nil
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

type optRSSCookieFlag struct {
	dst         *algebraic.Option[string]
	allowEmpty  bool
	deferredErr *error
}

func (f *optRSSCookieFlag) String() string { return "" }

func (f *optRSSCookieFlag) Set(raw string) error {
	if hasAutomationASCIICtrl(raw) {
		setDeferredFlagErr(f.deferredErr, fmt.Errorf("%w: --cookie must not contain control characters", ErrInvalidFlag))
		return nil
	}
	if !f.allowEmpty && strings.TrimSpace(raw) == "" {
		setDeferredFlagErr(f.deferredErr, fmt.Errorf("%w: --cookie must not be empty (use --clear-cookie to clear)", ErrInvalidFlag))
		return nil
	}
	if hasDeferredErr(f.deferredErr) {
		return nil
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

type rssHeaderMapFlag struct {
	dst         *map[string]string
	set         *bool
	deferredErr *error
}

func (f *rssHeaderMapFlag) String() string { return "" }

func (f *rssHeaderMapFlag) Set(raw string) error {
	if hasAutomationASCIICtrl(raw) {
		setDeferredFlagErr(f.deferredErr, fmt.Errorf("%w: --header must not contain control characters", ErrInvalidFlag))
		return nil
	}
	name, val, hasColon := strings.Cut(raw, ":")
	name = strings.TrimSpace(name)
	val = strings.TrimSpace(val)
	if !hasColon || !isValidHTTPHeaderName(name) {
		setDeferredFlagErr(f.deferredErr, fmt.Errorf("%w: --header must use \"Name: value\" format", ErrInvalidFlag))
		return nil
	}
	if hasDeferredErr(f.deferredErr) {
		return nil
	}
	if *f.dst == nil {
		*f.dst = make(map[string]string)
	}
	if _, exists := (*f.dst)[name]; !exists && len(*f.dst) >= maxRSSFeedHeaders {
		setDeferredFlagErr(f.deferredErr, fmt.Errorf("%w: --header exceeds maximum of %d entries", ErrInvalidFlag, maxRSSFeedHeaders))
		return nil
	}
	(*f.dst)[name] = val
	if f.set != nil {
		*f.set = true
	}
	return nil
}

type optRSSPollIntervalFlag struct {
	dst        *algebraic.Option[string]
	allowEmpty bool
}

func (f *optRSSPollIntervalFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optRSSPollIntervalFlag) Set(raw string) error {
	if raw == "" {
		if !f.allowEmpty {
			return errors.New("interval must not be empty")
		}
		*f.dst = algebraic.Some("")
		return nil
	}
	if err := validateCLIRSSPollInterval(raw); err != nil {
		return err
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

type optClearableStringFlag struct {
	dst        *algebraic.Option[string]
	allowEmpty bool
	noNULOnly  bool
}

func (f *optClearableStringFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optClearableStringFlag) Set(raw string) error {
	if f.noNULOnly {
		if strings.IndexByte(raw, 0) >= 0 {
			return errors.New("must not contain NUL byte")
		}
	} else if hasAutomationASCIICtrl(raw) {
		return errors.New("must not contain control characters")
	}
	if raw == "" && !f.allowEmpty {
		return errors.New("must not be empty")
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

type optClearableCategoryFlag struct {
	dst        *algebraic.Option[string]
	allowEmpty bool
}

func (f *optClearableCategoryFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optClearableCategoryFlag) Set(raw string) error {
	if raw == "" {
		if !f.allowEmpty {
			return errors.New("category must not be empty")
		}
		*f.dst = algebraic.Some("")
		return nil
	}
	cat, err := task.ParseCategoryName(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(cat.String())
	return nil
}

type optClearableTagListFlag struct {
	dst        *[]string
	set        *bool
	allowEmpty bool
}

func (f *optClearableTagListFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return strings.Join(*f.dst, ",")
}

func (f *optClearableTagListFlag) Set(raw string) error {
	if raw == "" {
		if !f.allowEmpty {
			return errors.New("tag must not be empty")
		}
		*f.dst = []string{}
		if f.set != nil {
			*f.set = true
		}
		return nil
	}
	parts := strings.Split(raw, ",")
	combined := append(make([]string, 0, len(*f.dst)+len(parts)), *f.dst...)
	for _, p := range parts {
		if p == "" {
			return errors.New("tag list contains empty element")
		}
		combined = append(combined, p)
	}
	norm, err := parseCLITagList(combined)
	if err != nil {
		return err
	}
	*f.dst = norm
	if f.set != nil {
		*f.set = true
	}
	return nil
}

type optClearableIdentListFlag struct {
	dst        *[]string
	set        *bool
	field      string
	allowEmpty bool
}

func (f *optClearableIdentListFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return strings.Join(*f.dst, ",")
}

func (f *optClearableIdentListFlag) Set(raw string) error {
	if raw == "" {
		if !f.allowEmpty {
			return fmt.Errorf("%s must not be empty", f.field)
		}
		*f.dst = []string{}
		if f.set != nil {
			*f.set = true
		}
		return nil
	}
	for part := range strings.SplitSeq(raw, ",") {
		if err := validateCLIAutomationIdent(part, f.field); err != nil {
			return err
		}
		if !slices.Contains(*f.dst, part) {
			*f.dst = append(*f.dst, part)
		}
	}
	if f.set != nil {
		*f.set = true
	}
	return nil
}

type optClearableMatchFieldsFlag struct {
	dst        *[]string
	set        *bool
	allowEmpty bool
}

func (f *optClearableMatchFieldsFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return strings.Join(*f.dst, ",")
}

func (f *optClearableMatchFieldsFlag) Set(raw string) error {
	if raw == "" {
		if !f.allowEmpty {
			return errors.New("match-fields must not be empty")
		}
		*f.dst = []string{}
		if f.set != nil {
			*f.set = true
		}
		return nil
	}
	next := append(make([]string, 0, len(*f.dst)+4), *f.dst...)
	for part := range strings.SplitSeq(raw, ",") {
		field := strings.ToLower(strings.TrimSpace(part))
		if field == "" || hasAutomationASCIICtrl(field) {
			return errors.New("match-fields contains empty or invalid element")
		}
		if !slices.Contains(next, field) {
			next = append(next, field)
		}
	}
	if err := validateCLIRSSRuleMatchFields(next); err != nil {
		return err
	}
	*f.dst = next
	if f.set != nil {
		*f.set = true
	}
	return nil
}

type optByteSizeFlag struct {
	dst *algebraic.Option[int64]
}

func (f *optByteSizeFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return strconv.FormatInt(v, 10)
	}
	return ""
}

func (f *optByteSizeFlag) Set(raw string) error {
	n, err := parseCLIByteSize(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(n)
	return nil
}

type optRSSRegexFlag struct {
	dst        *algebraic.Option[string]
	field      string
	allowEmpty bool
}

func (f *optRSSRegexFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optRSSRegexFlag) Set(raw string) error {
	if raw == "" {
		if !f.allowEmpty {
			return fmt.Errorf("%s must not be empty", f.field)
		}
		*f.dst = algebraic.Some("")
		return nil
	}
	if err := validateCLIRSSRuleRegex(f.field, raw); err != nil {
		return err
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

type rssSampleListFlag struct {
	dst *[]string
}

func (f *rssSampleListFlag) String() string { return "" }

func (f *rssSampleListFlag) Set(raw string) error {
	if strings.IndexByte(raw, 0) >= 0 {
		return errors.New("sample must not contain NUL byte")
	}
	if strings.TrimSpace(raw) == "" {
		return errors.New("sample must not be empty")
	}
	if len(*f.dst) >= maxTestRSSRuleSampleItems {
		return fmt.Errorf("sample exceeds maximum of %d items", maxTestRSSRuleSampleItems)
	}
	*f.dst = append(*f.dst, raw)
	return nil
}

type optRSSQueryFlag struct {
	dst *algebraic.Option[string]
}

func (f *optRSSQueryFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.OrElse("")
}

func (f *optRSSQueryFlag) Set(raw string) error {
	if hasAutomationASCIICtrl(raw) {
		return errors.New("query must not contain control characters")
	}
	if len(raw) > maxAutomationQueryBytes {
		return fmt.Errorf("query exceeds maximum length of %d bytes", maxAutomationQueryBytes)
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

func setDeferredFlagErr(dst *error, err error) {
	if dst != nil && *dst == nil {
		*dst = err
	}
}

func hasDeferredErr(dst *error) bool {
	return dst != nil && *dst != nil
}
