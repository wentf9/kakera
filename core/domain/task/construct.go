package task

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
)

var (
	ErrInvalidURI          = errors.New("task: invalid uri")
	ErrUnsupportedProtocol = errors.New("task: unsupported protocol")
)

func ValidateRawURI(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return fmt.Errorf("%w: empty or untrimmed uri", ErrInvalidURI)
	}
	if strings.ContainsAny(raw, "\x00\r\n") {
		return fmt.Errorf("%w: uri contains control character", ErrInvalidURI)
	}
	return nil
}

func ClassifyURIProtocol(raw string) (Protocol, bool) {
	switch {
	case isHLSURI(raw):
		return ProtocolHLS, true
	case isDASHURI(raw):
		return ProtocolDASH, true
	case isHTTPURI(raw):
		return ProtocolHTTP, true
	case isMagnetURI(raw):
		return ProtocolBitTorrent, true
	case isFTPURI(raw):
		return ProtocolFTP, true
	case isSFTPURI(raw):
		return ProtocolSFTP, true
	case isWebDAVURI(raw):
		return ProtocolWebDAV, true
	case isS3URI(raw):
		return ProtocolS3, true
	default:
		return ProtocolInvalid, false
	}
}

func ProtocolCanHandleURI(proto Protocol, raw string) bool {
	switch proto {
	case ProtocolHTTP:
		return isHTTPURI(raw) && !isHLSURI(raw) && !isDASHURI(raw)
	case ProtocolBitTorrent:
		return isMagnetURI(raw)
	case ProtocolHLS:
		return isHLSURI(raw)
	case ProtocolDASH:
		return isDASHURI(raw)
	case ProtocolFTP:
		return isFTPURI(raw)
	case ProtocolSFTP:
		return isSFTPURI(raw)
	case ProtocolWebDAV:
		return isWebDAVURI(raw)
	case ProtocolS3:
		return isS3URI(raw)
	default:
		return false
	}
}

func SelectProtocolForURIs(uris []string) (Protocol, error) {
	if len(uris) == 0 {
		return ProtocolInvalid, fmt.Errorf("%w: at least one URI is required", ErrInvalidURI)
	}
	for i, u := range uris {
		if err := ValidateRawURI(u); err != nil {
			return ProtocolInvalid, fmt.Errorf("uris[%d]: %w", i, err)
		}
	}
	proto, ok := ClassifyURIProtocol(uris[0])
	if !ok {
		return ProtocolInvalid, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, redact.URL(uris[0]))
	}
	for i := 1; i < len(uris); i++ {
		if !ProtocolCanHandleURI(proto, uris[i]) {
			return ProtocolInvalid, fmt.Errorf("%w: uris[%d] is incompatible with protocol %s", ErrInvalidURI, i, proto)
		}
	}
	return proto, nil
}

type ResolvedTaskDirs struct {
	TargetDir pathalg.LocalDir
	TempDir   algebraic.Option[pathalg.LocalDir]
}

func ResolveTaskDirs(
	eff option.EffectiveTaskOptions,
	defaultTarget pathalg.LocalDir,
	defaultTemp algebraic.Option[pathalg.LocalDir],
	flavor pathalg.LocalPathFlavor,
) (ResolvedTaskDirs, error) {
	if !flavor.IsValid() {
		return ResolvedTaskDirs{}, fmt.Errorf("%w: %v", pathalg.ErrInvalidFlavor, flavor)
	}

	var targetDir pathalg.LocalDir
	if rawDir, ok := eff.Dir.Get(); ok {
		parsed, err := pathalg.ParseLocalDirFor(rawDir, flavor)
		if err != nil {
			return ResolvedTaskDirs{}, err
		}
		targetDir = parsed
	} else if defaultTarget.IsValid() {
		if defaultTarget.Flavor() != flavor {
			return ResolvedTaskDirs{}, fmt.Errorf("%w: default target dir flavor %v != %v", pathalg.ErrInvalidFlavor, defaultTarget.Flavor(), flavor)
		}
		targetDir = defaultTarget
	} else {
		return ResolvedTaskDirs{}, fmt.Errorf("%w: target directory is not configured", pathalg.ErrInvalidDir)
	}

	var tempDir algebraic.Option[pathalg.LocalDir]
	if rawTemp, ok := eff.TempDir.Get(); ok {
		parsed, err := pathalg.ParseLocalDirFor(rawTemp, flavor)
		if err != nil {
			return ResolvedTaskDirs{}, err
		}
		tempDir = algebraic.Some(parsed)
	} else if dt, ok := defaultTemp.Get(); ok {
		if !dt.IsValid() {
			return ResolvedTaskDirs{}, fmt.Errorf("%w: default temp directory is invalid", pathalg.ErrInvalidDir)
		}
		if dt.Flavor() != flavor {
			return ResolvedTaskDirs{}, fmt.Errorf("%w: default temp dir flavor %v != %v", pathalg.ErrInvalidFlavor, dt.Flavor(), flavor)
		}
		tempDir = defaultTemp
	}

	return ResolvedTaskDirs{TargetDir: targetDir, TempDir: tempDir}, nil
}

func ValidateOutputPath(rawOut, partSuffix string, flavor pathalg.LocalPathFlavor) (pathalg.LocalRootedDest, error) {
	var zeroDest pathalg.LocalRootedDest
	dest, err := pathalg.ParseLocalRootedDestFor(rawOut, flavor)
	if err != nil {
		return zeroDest, err
	}
	if _, err := dest.WithSuffix(partSuffix); err != nil {
		return zeroDest, err
	}
	return dest, nil
}

func DeriveInitialName(
	explicitName string,
	outOpt algebraic.Option[string],
	uris []string,
	flavor pathalg.LocalPathFlavor,
	partSuffix string,
) string {
	if explicitName != "" {
		return explicitName
	}
	if rawOut, ok := outOpt.Get(); ok {
		if dest, err := pathalg.ParseLocalRootedDestFor(rawOut, flavor); err == nil {
			return dest.Base()
		}
	}
	if len(uris) > 0 {
		if base := urlPathBase(uris[0]); base != "" {
			return pathalg.SanitizeFileNameWithMaxBytesFor(base, max(pathalg.MaxComponentBytes-len(partSuffix), 1), flavor)
		}
	}
	return ""
}

type InitialURITaskSpec struct {
	ID               TaskID
	Protocol         Protocol
	QueueOrder       int64
	Name             string
	URIs             []string
	InfoHash         algebraic.Option[InfoHash]
	MetaBlob         []byte
	Options          option.TaskOptions
	Category         algebraic.Option[CategoryName]
	CategoryOptions  option.CategoryOptions
	DomainOptions    option.DomainOptions
	GlobalOptions    option.GlobalOptions
	Tags             []TagName
	DefaultTargetDir pathalg.LocalDir
	DefaultTempDir   algebraic.Option[pathalg.LocalDir]
	Flavor           pathalg.LocalPathFlavor
	PartSuffix       string
	Paused           bool
	Now              time.Time
}

func BuildInitialURITask(spec InitialURITaskSpec) (Task, error) {
	if len(spec.URIs) == 0 {
		return Task{}, fmt.Errorf("%w: at least one URI is required", ErrInvalidURI)
	}
	for i, u := range spec.URIs {
		if err := ValidateRawURI(u); err != nil {
			return Task{}, fmt.Errorf("uris[%d]: %w", i, err)
		}
	}
	if !spec.Protocol.IsValid() {
		return Task{}, fmt.Errorf("%w: %v", ErrInvalidProtocol, spec.Protocol)
	}
	infoHash := spec.InfoHash
	if ih, ok := infoHash.Get(); ok && !ih.IsValid() {
		return Task{}, fmt.Errorf("%w: invalid info hash", ErrInvalidInfoHash)
	}
	if infoHash.IsNone() {
		if ih, ok := ParseMagnetInfoHash(spec.URIs[0]); ok {
			infoHash = algebraic.Some(ih)
		}
	}
	normTags, err := NormalizeTagNames(spec.Tags)
	if err != nil {
		return Task{}, err
	}
	eff, err := option.Resolve(spec.Options, spec.CategoryOptions, spec.DomainOptions, spec.GlobalOptions)
	if err != nil {
		return Task{}, err
	}
	dirs, err := ResolveTaskDirs(eff, spec.DefaultTargetDir, spec.DefaultTempDir, spec.Flavor)
	if err != nil {
		return Task{}, err
	}
	if rawOut, ok := eff.Out.Get(); ok {
		if _, err := ValidateOutputPath(rawOut, spec.PartSuffix, spec.Flavor); err != nil {
			return Task{}, err
		}
	}
	state := StatePending
	if spec.Paused {
		state = StatePaused
	}
	t := Task{
		ID:              spec.ID,
		Protocol:        spec.Protocol,
		State:           state,
		FinalizingPhase: FinalizingPhaseNone,
		QueueOrder:      spec.QueueOrder,
		Name:            DeriveInitialName(spec.Name, eff.Out, spec.URIs, spec.Flavor, spec.PartSuffix),
		URIs:            slices.Clone(spec.URIs),
		InfoHash:        infoHash,
		MetaBlob:        cloneBytes(spec.MetaBlob),
		TempDir:         dirs.TempDir,
		TargetDir:       dirs.TargetDir,
		Options:         spec.Options.Clone(),
		Category:        spec.Category,
		Tags:            normTags,
		ErrorKind:       ErrorNone,
		CreatedAt:       spec.Now,
		UpdatedAt:       spec.Now,
	}
	if err := t.Validate(); err != nil {
		return Task{}, err
	}
	return t, nil
}

func isHTTPURI(raw string) bool {
	_, ok := splitAuthorityURI(raw, "http://", "https://")
	return ok
}

func isHLSURI(raw string) bool {
	if _, ok := splitAuthorityURI(raw, "hls+http://", "hls+https://"); ok {
		return true
	}
	pathPart, ok := splitAuthorityURI(raw, "http://", "https://")
	return ok && strings.HasSuffix(strings.ToLower(pathPart), ".m3u8")
}

func isDASHURI(raw string) bool {
	if _, ok := splitAuthorityURI(raw, "dash+http://", "dash+https://"); ok {
		return true
	}
	pathPart, ok := splitAuthorityURI(raw, "http://", "https://")
	return ok && strings.HasSuffix(strings.ToLower(pathPart), ".mpd")
}

func isFTPURI(raw string) bool {
	_, ok := splitAuthorityURI(raw, "ftp://", "ftps://")
	return ok
}

func isSFTPURI(raw string) bool {
	_, ok := splitAuthorityURI(raw, "sftp://")
	return ok
}

func isWebDAVURI(raw string) bool {
	_, ok := splitAuthorityURI(raw, "webdav://", "webdavs://")
	return ok
}

func isS3URI(raw string) bool {
	_, ok := splitAuthorityURI(raw, "s3://")
	return ok
}

func isMagnetURI(raw string) bool {
	const prefix = "magnet:"
	if len(raw) <= len(prefix) || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\x00\r\n") {
		return false
	}
	return strings.EqualFold(raw[:len(prefix)], prefix)
}

func splitAuthorityURI(raw string, schemes ...string) (string, bool) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", false
	}
	for i := range len(raw) {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return "", false
		}
	}
	var rest string
	matched := false
	for _, scheme := range schemes {
		if len(raw) > len(scheme) && strings.EqualFold(raw[:len(scheme)], scheme) {
			rest = raw[len(scheme):]
			matched = true
			break
		}
	}
	if !matched {
		return "", false
	}
	authority, pathPart := splitAuthorityAndPath(rest)
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	if authority == "" {
		return "", false
	}
	if authority[0] == '[' {
		return pathPart, strings.IndexByte(authority, ']') > 1
	}
	host, _, _ := strings.Cut(authority, ":")
	return pathPart, host != ""
}

func splitAuthorityAndPath(rest string) (authority, pathPart string) {
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		return rest, ""
	}
	authority = rest[:end]
	if rest[end] == '/' {
		tail := rest[end:]
		if q := strings.IndexAny(tail, "?#"); q >= 0 {
			pathPart = tail[:q]
		} else {
			pathPart = tail
		}
	}
	return authority, pathPart
}

func urlPathBase(rawURI string) string {
	u, err := url.Parse(rawURI)
	if err != nil || u.Path == "" || u.Path == "/" {
		return ""
	}
	base := path.Base(u.Path)
	if base == "." || base == "/" {
		return ""
	}
	return base
}
