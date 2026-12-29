package cli

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	DefaultOpenListTempPrefix = "/tmp/temp/aria2"
	DefaultOpenListInterval   = 15 * time.Second
	DefaultOpenListMaxDepth   = 6
	EnvOpenListToken          = "OPENLIST_TOKEN"
)

type OpenListBridgeFlags struct {
	Client                     ClientFlags
	TempPrefixes, ScanRoots    []string
	OpenListURL, OpenListToken string
	StorageMap                 []StorageMapping
	Interval                   time.Duration
	MaxDepth                   int
	Once, DryRun               bool
}

type BridgeAction struct {
	TaskID  string `json:"task_id"`
	FromDir string `json:"from_dir"`
	ToDir   string `json:"to_dir,omitempty"`
	Action  string `json:"action"`
	Detail  string `json:"detail,omitempty"`
}

type bridgeRunner struct {
	client    *APIClient
	f         OpenListBridgeFlags
	olToken   string
	openDirFS func(string) (fs.FS, io.Closer, error)
	errOut    io.Writer
}

func (r *bridgeRunner) findMatches(ctx context.Context, taskDir string, selected []TaskFileDTO, olDirs []openListDir) ([]string, error) {
	cleanSrc := cleanSlash(taskDir)
	firstTop, _, _ := strings.Cut(selected[0].Path, "/")
	suffixes := openListCandidateSuffixes(selected)
	var matches []string
	seenKeys := make(map[string]struct{})
	for _, base := range olDirs {
		for _, cand := range openListCandidates(base, suffixes) {
			if err := r.testCandidateDir(ctx, cand, cleanSrc, selected, seenKeys, &matches); err != nil {
				return nil, err
			}
			if len(matches) > 1 {
				return matches, nil
			}
		}
	}
	if len(matches) > 0 {
		return matches, nil
	}
	for _, root := range r.f.ScanRoots {
		if err := r.scanRoot(ctx, root, cleanSrc, firstTop, selected, &matches); err != nil || len(matches) > 1 {
			return matches, err
		}
	}
	return matches, nil
}

func (r *bridgeRunner) testCandidateDir(ctx context.Context, raw, cleanSrc string, selected []TaskFileDTO, seenKeys map[string]struct{}, matches *[]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cand, flavor := cleanLocalDir(raw)
	if cand == "" || sameLocalDir(cand, cleanSrc) || withinPrefixes(cand, r.f.TempPrefixes) || len(*matches) > 1 {
		return nil
	}
	candKey := localPathKey(cand, flavor)
	if _, dup := seenKeys[candKey]; dup {
		return nil
	}
	seenKeys[candKey] = struct{}{}
	rofs, closer, err := r.openDirFS(cand)
	if err != nil {
		return r.handleCandidateFSErr(cand, err)
	}
	ok, mErr := r.matchesAllFiles(ctx, rofs, ".", cand, selected)
	_ = closer.Close()
	if mErr == nil && ok {
		*matches = append(*matches, cand)
	}
	return mErr
}

func (r *bridgeRunner) scanRoot(ctx context.Context, root, cleanSrc, firstTop string, selected []TaskFileDTO, matches *[]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cleanRoot, rootFlavor := cleanLocalDir(root)
	if cleanRoot == "" {
		return nil
	}
	rofs, closer, err := r.openDirFS(cleanRoot)
	if err != nil {
		return r.handleCandidateFSErr(cleanRoot, err)
	}
	defer func() { _ = closer.Close() }()
	return r.walkScanDir(ctx, rofs, cleanRoot, rootFlavor, ".", 0, cleanSrc, firstTop, selected, matches)
}

func (r *bridgeRunner) walkScanDir(
	ctx context.Context,
	rofs fs.FS,
	root string,
	rootFlavor pathalg.LocalPathFlavor,
	relDir string,
	depth int,
	cleanSrc, firstTop string,
	selected []TaskFileDTO,
	matches *[]string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := fs.ReadDir(rofs, relDir)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			_, _ = fmt.Fprintf(r.errOut, "openlist-bridge: permission denied scanning %s: %s\n", redact.Text(joinSlashDir(root, relDir)), r.redactOL(err.Error()))
		}
		return nil
	}
	if err := r.matchScanDirEntries(ctx, rofs, root, rootFlavor, relDir, entries, cleanSrc, firstTop, selected, matches); err != nil {
		return err
	}
	if depth >= r.f.MaxDepth || len(*matches) > 1 {
		return nil
	}
	for _, e := range entries {
		if e.IsDir() && e.Type()&fs.ModeSymlink == 0 {
			if err := r.walkScanDir(ctx, rofs, root, rootFlavor, path.Join(relDir, e.Name()), depth+1, cleanSrc, firstTop, selected, matches); err != nil || len(*matches) > 1 {
				return err
			}
		}
	}
	return nil
}

func (r *bridgeRunner) matchScanDirEntries(
	ctx context.Context,
	rofs fs.FS,
	root string,
	rootFlavor pathalg.LocalPathFlavor,
	relDir string,
	entries []fs.DirEntry,
	cleanSrc, firstTop string,
	selected []TaskFileDTO,
	matches *[]string,
) error {
	for _, e := range entries {
		if !samePathSegment(e.Name(), firstTop, rootFlavor) {
			continue
		}
		if e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		cand := joinSlashDir(root, relDir)
		if sameLocalDir(cand, cleanSrc) || withinPrefixes(cand, r.f.TempPrefixes) || containsLocalDir(*matches, cand) {
			return nil
		}
		ok, mErr := r.matchesAllFiles(ctx, rofs, relDir, cand, selected)
		if mErr != nil {
			return mErr
		}
		if ok {
			*matches = append(*matches, cand)
		}
		return nil
	}
	return nil
}

type lstatFS interface {
	Lstat(name string) (fs.FileInfo, error)
}

func lstatNoFollow(rofs fs.FS, baseRel, fileRel string) (fs.FileInfo, error) {
	lf, ok := rofs.(lstatFS)
	if !ok {
		return nil, fmt.Errorf("%w: filesystem reader does not support no-follow lstat", ErrInvalidAPIConfig)
	}
	if !fs.ValidPath(baseRel) || !fs.ValidPath(fileRel) || fileRel == "." {
		return nil, fmt.Errorf("%w: invalid relative path", fs.ErrInvalid)
	}
	rel := path.Join(baseRel, fileRel)
	if !fs.ValidPath(rel) || rel == "." {
		return nil, fmt.Errorf("%w: invalid relative path", fs.ErrInvalid)
	}
	segs := strings.Split(rel, "/")
	var cur string
	var fi fs.FileInfo
	for i, seg := range segs {
		if i == 0 {
			cur = seg
		} else {
			cur += "/" + seg
		}
		var err error
		fi, err = lf.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: %q is a symlink", fs.ErrInvalid, cur)
		}
		if i < len(segs)-1 && !fi.IsDir() {
			return nil, fmt.Errorf("%w: %q is not a directory", fs.ErrInvalid, cur)
		}
	}
	return fi, nil
}

func (r *bridgeRunner) matchesAllFiles(ctx context.Context, rofs fs.FS, baseRel, displayBase string, selected []TaskFileDTO) (bool, error) {
	for _, sf := range selected {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		fi, err := lstatNoFollow(rofs, baseRel, sf.Path)
		if err != nil {
			if hErr := r.handleCandidateFSErr(joinSlashDir(displayBase, sf.Path), err); hErr != nil {
				return false, hErr
			}
			return false, nil
		}
		if !fi.Mode().IsRegular() || fi.Size() != sf.Length {
			return false, nil
		}
	}
	return true, nil
}

func (r *bridgeRunner) handleCandidateFSErr(target string, err error) error {
	if isNotExistOrNonDirFSErr(err) {
		return nil
	}
	if errors.Is(err, fs.ErrPermission) {
		_, _ = fmt.Fprintf(r.errOut, "openlist-bridge: permission denied inspecting %s: %s\n", redact.Text(target), r.redactOL(err.Error()))
		return nil
	}
	return err
}

func (r *bridgeRunner) openListHTTPClient() *http.Client {
	var cloned http.Client
	if r.client != nil && r.client.httpClient != nil {
		cloned = *r.client.httpClient
	}
	cloned.CheckRedirect = rejectAPIRedirect
	return &cloned
}

func (r *bridgeRunner) fetchOpenListDirs(ctx context.Context) ([]openListDir, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, r.client.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, r.f.OpenListURL+"/api/task/offline_download_transfer/done", nil)
	if err != nil {
		return nil, fmt.Errorf("%w: openlist request: %s", ErrAPIRequest, r.redactOL(err.Error()))
	}
	if r.olToken != "" {
		req.Header.Set("Authorization", r.olToken)
	}
	resp, err := r.openListHTTPClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: openlist request: %s", ErrAPIRequest, r.redactOL(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read openlist response: %s", ErrAPIRequest, r.redactOL(err.Error()))
	}
	if len(body) > maxAPIResponseBytes {
		return nil, fmt.Errorf("%w: openlist response exceeds %d bytes", ErrAPIRequest, maxAPIResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: openlist HTTP %d", ErrAPIStatus, resp.StatusCode)
	}
	return r.decodeOpenListDirs(body)
}

type openListTransferItem struct {
	Name        string `json:"name"`
	Status      string `json:"status"`
	Error       string `json:"error"`
	Destination string `json:"destination"`
	Dst         string `json:"dst"`
}

type openListDirKey struct {
	dir       string
	localRoot string
}

func (r *bridgeRunner) decodeOpenListDirs(body []byte) ([]openListDir, error) {
	var envelope struct {
		Code *int           `json:"code"`
		Data jsontext.Value `json:"data"`
	}
	if err := jsonv2.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("%w: decode openlist response: %s", ErrAPIRequest, r.redactOL(err.Error()))
	}
	if envelope.Code == nil {
		return nil, fmt.Errorf("%w: openlist response missing code", ErrAPIStatus)
	}
	// OpenList uses HTTP-style code 200 on success; fail closed on any other code (including 0)
	// before decoding data, because error payloads may carry null, string, or object data.
	if *envelope.Code != http.StatusOK {
		return nil, fmt.Errorf("%w: openlist code %d", ErrAPIStatus, *envelope.Code)
	}
	trimmedData := bytes.TrimSpace(envelope.Data)
	if len(trimmedData) == 0 || bytes.Equal(trimmedData, []byte("null")) {
		return nil, nil
	}
	var items []openListTransferItem
	if err := jsonv2.Unmarshal(trimmedData, &items); err != nil {
		return nil, fmt.Errorf("%w: decode openlist data: %s", ErrAPIRequest, r.redactOL(err.Error()))
	}
	var dirs []openListDir
	seen := make(map[openListDirKey]struct{})
	for _, it := range items {
		r.appendOpenListItemDirs(it, seen, &dirs)
	}
	return dirs, nil
}

func (r *bridgeRunner) appendOpenListItemDirs(it openListTransferItem, seen map[openListDirKey]struct{}, dirs *[]openListDir) {
	if strings.TrimSpace(it.Error) != "" {
		return
	}
	for _, vp := range append([]string{it.Destination, it.Dst}, append(parseTransferText(it.Name), parseTransferText(it.Status)...)...) {
		local, localRoot, ok := mapVirtualPath(vp, r.f.StorageMap)
		if !ok {
			continue
		}
		key := openListDirKey{dir: localDirKey(local), localRoot: localDirKey(localRoot)}
		if key.dir == "" || key.localRoot == "" {
			continue
		}
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			*dirs = append(*dirs, openListDir{dir: local, localRoot: localRoot})
		}
	}
}

func (r *bridgeRunner) redactOL(raw string) string {
	s := r.client.redactString(raw)
	if r.olToken != "" {
		return strings.ReplaceAll(s, r.olToken, redact.Placeholder)
	}
	return s
}
