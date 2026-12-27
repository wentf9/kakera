package rangesteal

import (
	"errors"
	"fmt"
	"net/textproto"
	"net/url"
	"strings"

	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func buildFetchOptions(opts option.EffectiveTaskOptions, expectedETag, expectedLastMod string, expectedTotalLength int64) ports.FetchOptions {
	var hdrs map[string][]string
	if len(opts.Header) > 0 {
		hdrs = make(map[string][]string, len(opts.Header))
		for _, line := range opts.Header {
			name, val, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			key := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(name))
			if key == "" {
				continue
			}
			hdrs[key] = append(hdrs[key], strings.TrimSpace(val))
		}
	}
	return ports.FetchOptions{
		Headers:              hdrs,
		UserAgent:            opts.UserAgent,
		Referer:              opts.Referer.OrElse(""),
		ProxyURL:             opts.AllProxy.OrElse(""),
		ExpectedETag:         expectedETag,
		ExpectedLastModified: expectedLastMod,
		ExpectedTotalLength:  max(expectedTotalLength, 0),
		ConnectTimeout:       opts.ConnectTimeout,
		RequestTimeout:       opts.Timeout,
		SkipVerifyTLS:        !opts.CheckCertificate,
	}
}

func resolveTargetAndPartDest(
	t *task.Task,
	uris []string,
	opts option.EffectiveTaskOptions,
	meta ports.ResourceMeta,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (targetDest, partDest pathalg.LocalRootedDest, err error) {
	var zero pathalg.LocalRootedDest
	if err := pathalg.ValidatePartSuffixFor(partSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return zero, zero, err
	}
	maxBaseBytes := pathalg.MaxComponentBytes - len(partSuffix)
	if len(t.Files) > 0 && t.Files[0].RelPath.IsValid() && t.Files[0].RelPath.Flavor() == flavor {
		targetDest = t.Files[0].RelPath
		partDest, err = targetDest.WithSuffix(partSuffix)
		if err != nil {
			return zero, zero, err
		}
		return targetDest, partDest, nil
	}

	if outRaw, ok := opts.Out.Get(); ok && strings.TrimSpace(outRaw) != "" {
		targetDest, err = resolveExplicitOutDest(outRaw, maxBaseBytes, partSuffix, flavor)
		if err != nil {
			return zero, zero, err
		}
	} else {
		fallbackURIs := uris
		if len(fallbackURIs) == 0 {
			fallbackURIs = t.URIs
		}
		rawName := selectAutoFileName(meta, fallbackURIs)
		sanitized := pathalg.SanitizeFileNameWithMaxBytesFor(rawName, maxBaseBytes, flavor)
		targetDest, err = pathalg.LocalRootedDestFromComponentsFor(flavor, sanitized)
		if err != nil {
			return zero, zero, err
		}
	}

	partDest, err = targetDest.WithSuffix(partSuffix)
	if err != nil {
		return zero, zero, err
	}
	return targetDest, partDest, nil
}

func resolveExplicitOutDest(
	outRaw string,
	maxBaseBytes int,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (pathalg.LocalRootedDest, error) {
	var zero pathalg.LocalRootedDest
	dest, err := pathalg.ParseLocalRootedDestFor(outRaw, flavor)
	if err == nil {
		if _, sufErr := dest.WithSuffix(partSuffix); sufErr == nil {
			return dest, nil
		}
		sanitizedBase := pathalg.SanitizeFileNameWithMaxBytesFor(dest.Base(), maxBaseBytes, flavor)
		return dest.WithBase(sanitizedBase)
	}
	if errors.Is(err, pathalg.ErrPathTraversal) ||
		errors.Is(err, pathalg.ErrContainsNUL) ||
		errors.Is(err, pathalg.ErrInvalidUTF8) ||
		strings.ContainsAny(outRaw, `/\`) {
		return zero, err
	}
	sanitized := pathalg.SanitizeFileNameWithMaxBytesFor(outRaw, maxBaseBytes, flavor)
	return pathalg.LocalRootedDestFromComponentsFor(flavor, sanitized)
}

func selectAutoFileName(meta ports.ResourceMeta, uris []string) string {
	if suggested := extractUntrustedBase(meta.SuggestedFileName); suggested != "" {
		return suggested
	}
	if meta.FinalURI != "" {
		if base := extractURLBaseName(meta.FinalURI); base != "" {
			return base
		}
	}
	for _, u := range uris {
		if base := extractURLBaseName(u); base != "" {
			return base
		}
	}
	return pathalg.DefaultSanitizedFileName
}

func extractUntrustedBase(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	idx := strings.LastIndexAny(trimmed, `/\`)
	if idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return ""
	}
	return trimmed
}

func extractURLBaseName(rawURI string) string {
	u, err := url.Parse(rawURI)
	if err != nil {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "" {
		return ""
	}
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		p = p[idx+1:]
	}
	return extractUntrustedBase(p)
}

func resolveInitialSegments(prior task.TaskProgress, meta ports.ResourceMeta, allowContinue bool) (interval.Set, bool) {
	if prior.Segments.IsEmpty() {
		return interval.Empty(), false
	}
	if !allowContinue || !meta.AcceptRanges || meta.ContentLength <= 0 {
		return interval.Empty(), true
	}
	if prior.TotalLength >= 0 && meta.ContentLength != prior.TotalLength {
		return interval.Empty(), true
	}
	if prior.ETag != "" && meta.ETag != prior.ETag {
		return interval.Empty(), true
	}
	if prior.LastModified != "" && meta.LastModified != prior.LastModified {
		return interval.Empty(), true
	}
	for _, r := range prior.Segments.Ranges() {
		if r.End > meta.ContentLength {
			return interval.Empty(), true
		}
	}
	return prior.Segments, false
}

type partPrepResult struct {
	resolvedSegs interval.Set
	partReset    bool
	partWiped    bool
}

func prepareWorkDirAndCheckSpace(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	partDest pathalg.LocalRootedDest,
	contentLength int64,
	initialSegs interval.Set,
	validatorReset bool,
) (partPrepResult, error) {
	if err := fs.EnsureRoot(workDir, dirPerm); err != nil {
		return partPrepResult{}, err
	}
	res := partPrepResult{resolvedSegs: initialSegs}
	maxSegEnd := maxSegmentEnd(initialSegs)

	var existingSize int64
	err := fs.WithRoot(workDir, func(root ports.RootHandle) error {
		var inspectErr error
		res, existingSize, inspectErr = inspectOrResetPartFile(root, partDest, contentLength, res.resolvedSegs, maxSegEnd, validatorReset)
		return inspectErr
	})
	if err != nil {
		return partPrepResult{partReset: res.partReset, partWiped: res.partWiped}, err
	}
	if err := checkAvailableSpace(fs, workDir, contentLength, existingSize); err != nil {
		return partPrepResult{partReset: res.partReset, partWiped: res.partWiped}, err
	}
	return res, nil
}

func inspectOrResetPartFile(
	root ports.RootHandle,
	partDest pathalg.LocalRootedDest,
	contentLength int64,
	segs interval.Set,
	maxSegEnd int64,
	validatorReset bool,
) (partPrepResult, int64, error) {
	info, statErr := root.Lstat(partDest)
	if errors.Is(statErr, ports.ErrNotFound) {
		if !segs.IsEmpty() {
			return partPrepResult{partReset: true, partWiped: true}, 0, nil
		}
		return partPrepResult{resolvedSegs: segs, partWiped: validatorReset}, 0, nil
	}
	if statErr != nil {
		return partPrepResult{}, 0, statErr
	}
	if info.IsDir {
		return partPrepResult{}, 0, fmt.Errorf("%w: temporary path %s is a directory", ports.ErrInvalidArgument, partDest.SlashPath())
	}
	if segs.IsEmpty() {
		if err := removeIfPresent(root, partDest); err != nil {
			return partPrepResult{}, 0, err
		}
		return partPrepResult{partWiped: true}, 0, nil
	}
	if info.Size < maxSegEnd || (contentLength >= 0 && info.Size > contentLength) {
		if err := removeIfPresent(root, partDest); err != nil {
			return partPrepResult{}, 0, err
		}
		return partPrepResult{partReset: true, partWiped: true}, 0, nil
	}
	return partPrepResult{resolvedSegs: segs}, info.Size, nil
}

func removeIfPresent(root ports.RootHandle, dest pathalg.LocalRootedDest) error {
	if err := root.Remove(dest); err != nil && !errors.Is(err, ports.ErrNotFound) {
		return err
	}
	return nil
}

func checkAvailableSpace(fs ports.ScopedRootFS, workDir pathalg.LocalDir, contentLength, existingSize int64) error {
	space, err := fs.StatSpace(workDir)
	if err != nil {
		return err
	}
	if contentLength <= 0 {
		return nil
	}
	needed := max(contentLength-existingSize, int64(0))
	if uint64(needed) > space.AvailableBytes {
		return fmt.Errorf(
			"%w: need %d bytes, available %d bytes",
			ports.ErrInsufficientSpace,
			needed,
			space.AvailableBytes,
		)
	}
	return nil
}

func maxSegmentEnd(segs interval.Set) int64 {
	ranges := segs.Ranges()
	if len(ranges) == 0 {
		return 0
	}
	return ranges[len(ranges)-1].End
}
