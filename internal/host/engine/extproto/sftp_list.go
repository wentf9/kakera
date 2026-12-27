package extproto

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/pathalg"
)

type sftpDirBFSItem struct {
	remoteDir string
	relPrefix []string
	depth     int
}

type sftpListState struct {
	maxDepth        int
	maxFiles        int
	maxListingBytes int64
	maxRawEntries   int
	totalBytes      int64
	rawSeen         int
	visitedDirs     map[string]struct{}
	seenFiles       map[string]struct{}
	entries         []remoteListedEntry
}

func normalizeSFTPDirPath(p string) string {
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return "/"
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "/" + trimmed
	}
	return trimmed
}

func joinSFTPPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

func listSFTPRecursive(
	ctx context.Context,
	wire *sftpWireClient,
	rawRootDir string,
	maxDepth int,
	maxFiles int,
	maxListingBytes int64,
) ([]remoteListedEntry, error) {
	rootDir := normalizeSFTPDirPath(rawRootDir)
	st := &sftpListState{
		maxDepth:        maxDepth,
		maxFiles:        maxFiles,
		maxListingBytes: maxListingBytes,
		maxRawEntries:   max(maxFiles*8, 32768),
		visitedDirs:     map[string]struct{}{rootDir: {}},
		seenFiles:       make(map[string]struct{}),
	}
	queue := []sftpDirBFSItem{{remoteDir: rootDir, depth: 0}}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := queue[0]
		queue = queue[1:]

		nextSubDirs, err := listOneSFTPDir(ctx, wire, cur, st)
		if err != nil {
			return nil, err
		}
		queue = append(queue, nextSubDirs...)
	}

	if len(st.entries) == 0 {
		return nil, wrapRedactedErr(ErrEmptyDirectory, "SFTP directory contains no downloadable files", nil)
	}
	return st.entries, nil
}

func listOneSFTPDir(
	ctx context.Context,
	wire *sftpWireClient,
	cur sftpDirBFSItem,
	st *sftpListState,
) ([]sftpDirBFSItem, error) {
	handle, err := wire.openDir(cur.remoteDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if ctx.Err() == nil {
			_ = wire.closeHandle(handle)
		}
	}()

	var subDirs []sftpDirBFSItem
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, wireBytes, eof, err := wire.readDir(handle)
		if err != nil {
			return nil, err
		}
		st.totalBytes += wireBytes
		if st.maxListingBytes > 0 && st.totalBytes > st.maxListingBytes {
			return nil, wrapRedactedErr(ErrRecursiveLimitExceeded, "SFTP recursive listing byte limit exceeded", nil)
		}
		if eof || len(batch) == 0 {
			return subDirs, nil
		}
		if err := processSFTPDirBatch(wire, cur, batch, st, &subDirs); err != nil {
			return nil, err
		}
	}
}

func processSFTPDirBatch(
	wire *sftpWireClient,
	cur sftpDirBFSItem,
	batch []sftpDirEntry,
	st *sftpListState,
	subDirs *[]sftpDirBFSItem,
) error {
	for _, de := range batch {
		st.rawSeen++
		if st.maxFiles > 0 && st.rawSeen > st.maxRawEntries {
			return wrapRedactedErr(ErrRecursiveLimitExceeded, "SFTP cumulative directory entry count exceeds safe listing limit", nil)
		}
		sub, added, err := classifySFTPDirEntry(wire, cur, de, st)
		if err != nil {
			return err
		}
		if added {
			*subDirs = append(*subDirs, sub)
		}
	}
	return nil
}

func classifySFTPDirEntry(
	wire *sftpWireClient,
	cur sftpDirBFSItem,
	de sftpDirEntry,
	st *sftpListState,
) (sub sftpDirBFSItem, isSubDir bool, err error) {
	if de.name == "" || de.name == "." || de.name == ".." || hasControlChars(de.name) {
		return sftpDirBFSItem{}, false, nil
	}
	if strings.ContainsRune(de.name, '/') {
		return sftpDirBFSItem{}, false, fmt.Errorf("%w: SFTP directory entry %q contains '/'", pathalg.ErrPathTraversal, de.name)
	}

	fullPath := joinSFTPPath(cur.remoteDir, de.name)
	attrs := de.attrs
	if !attrs.hasMode || (attrs.isRegular() && !attrs.hasSize) {
		lstatAttrs, lErr := wire.lstat(fullPath)
		if lErr != nil {
			return sftpDirBFSItem{}, false, lErr
		}
		attrs = lstatAttrs
	}
	if !attrs.hasMode || attrs.isSymlink() {
		return sftpDirBFSItem{}, false, nil
	}
	if attrs.isDir() {
		nextDepth := cur.depth + 1
		if st.maxDepth > 0 && nextDepth > st.maxDepth {
			return sftpDirBFSItem{}, false, wrapRedactedErr(
				ErrRecursiveLimitExceeded,
				fmt.Sprintf("SFTP recursive depth %d exceeds limit %d", nextDepth, st.maxDepth),
				nil,
			)
		}
		if _, seen := st.visitedDirs[fullPath]; seen {
			return sftpDirBFSItem{}, false, nil
		}
		st.visitedDirs[fullPath] = struct{}{}
		return sftpDirBFSItem{
			remoteDir: fullPath,
			relPrefix: appendSegCopy(cur.relPrefix, de.name),
			depth:     nextDepth,
		}, true, nil
	}
	if !attrs.isRegular() {
		// Skip FIFOs, sockets, and device special files.
		return sftpDirBFSItem{}, false, nil
	}
	if _, dup := st.seenFiles[fullPath]; dup {
		return sftpDirBFSItem{}, false, nil
	}
	st.seenFiles[fullPath] = struct{}{}
	if !attrs.hasSize {
		return sftpDirBFSItem{}, false, wrapRedactedErr(ErrProtocol, "SFTP regular file entry missing size", nil)
	}

	lastMod := ""
	if attrs.hasMTime && attrs.mtime > 0 {
		lastMod = strconv.FormatUint(uint64(attrs.mtime), 10)
	}
	st.entries = append(st.entries, remoteListedEntry{
		RelSegments:  appendSegCopy(cur.relPrefix, de.name),
		RemoteKey:    fullPath,
		Size:         attrs.size,
		LastModified: lastMod,
		AcceptRanges: true,
	})
	if st.maxFiles > 0 && len(st.entries) > st.maxFiles {
		return sftpDirBFSItem{}, false, wrapRedactedErr(
			ErrRecursiveLimitExceeded,
			fmt.Sprintf("SFTP recursive file count exceeds limit %d", st.maxFiles),
			nil,
		)
	}
	return sftpDirBFSItem{}, false, nil
}
