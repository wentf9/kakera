package hls

import (
	"context"
	"errors"
	"io"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

func mergeStagedTrackToPartFile(
	ctx context.Context,
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	gid string,
	trackIdx int,
	multiTrack bool,
	isWebVTT bool,
	pl *Playlist,
	partDest pathalg.LocalRootedDest,
) (int64, error) {
	flavor := fs.LocalPathFlavor()
	if err := ensureParentDirs(fs, workDir, partDest); err != nil {
		return 0, err
	}
	tmpDest, err := mergeTempDestForTrack(partDest, gid, trackIdx, multiTrack)
	if err != nil {
		return 0, err
	}

	var totalWritten int64
	err = fs.WithRoot(workDir, func(root ports.RootHandle) error {
		written, wErr := writeMergedPartInRoot(ctx, root, tmpDest, partDest, gid, trackIdx, multiTrack, isWebVTT, flavor, pl)
		if wErr != nil {
			return wErr
		}
		totalWritten = written
		return nil
	})
	if err != nil {
		return 0, err
	}
	return totalWritten, nil
}

func writeMergedPartInRoot(
	ctx context.Context,
	root ports.RootHandle,
	tmpDest, partDest pathalg.LocalRootedDest,
	gid string,
	trackIdx int,
	multiTrack, isWebVTT bool,
	flavor pathalg.LocalPathFlavor,
	pl *Playlist,
) (int64, error) {
	if rErr := root.Remove(tmpDest); rErr != nil && !errors.Is(rErr, ports.ErrNotFound) {
		return 0, rErr
	}
	dst, oErr := root.OpenWriteNew(tmpDest, defaultFilePerm)
	if oErr != nil {
		return 0, oErr
	}
	committed := false
	openDst := dst
	defer func() {
		if openDst != nil {
			_ = openDst.Close()
		}
		if !committed {
			_ = root.Remove(tmpDest)
		}
	}()

	written, cErr := writeMergedTrackPayload(ctx, root, dst, gid, trackIdx, multiTrack, isWebVTT, flavor, pl)
	if cErr != nil {
		return 0, cErr
	}
	syncErr := dst.Sync()
	openDst = nil
	if closeErr := errors.Join(syncErr, dst.Close()); closeErr != nil {
		return 0, closeErr
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if renErr := root.Rename(tmpDest, partDest); renErr != nil {
		return 0, renErr
	}
	if sErr := syncParentDirInRoot(root, partDest); sErr != nil {
		return 0, sErr
	}
	committed = true
	return written, nil
}

func writeMergedTrackPayload(
	ctx context.Context,
	root ports.RootHandle,
	dst io.Writer,
	gid string,
	trackIdx int,
	multiTrack, isWebVTT bool,
	flavor pathalg.LocalPathFlavor,
	pl *Playlist,
) (int64, error) {
	if isWebVTT {
		return streamMergeWebVTTItems(ctx, root, dst, gid, trackIdx, multiTrack, flavor, pl)
	}
	return streamMergePlaylistItems(ctx, root, dst, gid, trackIdx, multiTrack, flavor, pl)
}

func streamMergePlaylistItems(
	ctx context.Context,
	root ports.RootHandle,
	dst io.Writer,
	gid string,
	trackIdx int,
	multiTrack bool,
	flavor pathalg.LocalPathFlavor,
	pl *Playlist,
) (int64, error) {
	buf := make([]byte, mergeCopyBufferBytes)
	var total int64
	lastWrittenMap := -1

	for _, seg := range pl.Segments {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		if seg.MapIndex != NoMapIndex && seg.MapIndex != lastWrittenMap {
			mDest, err := stageTrackMapDest(gid, trackIdx, seg.MapIndex, multiTrack, flavor)
			if err != nil {
				return total, err
			}
			n, err := copyScopedFile(ctx, root, mDest, dst, buf)
			if err != nil {
				return total, err
			}
			total += n
			lastWrittenMap = seg.MapIndex
		}
		sDest, err := stageTrackSegDest(gid, trackIdx, seg.Index, multiTrack, flavor)
		if err != nil {
			return total, err
		}
		n, err := copyScopedFile(ctx, root, sDest, dst, buf)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func streamMergeWebVTTItems(
	ctx context.Context,
	root ports.RootHandle,
	dst io.Writer,
	gid string,
	trackIdx int,
	multiTrack bool,
	flavor pathalg.LocalPathFlavor,
	pl *Playlist,
) (int64, error) {
	merger := NewWebVTTMerger()
	var total int64
	for _, seg := range pl.Segments {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		sDest, err := stageTrackSegDest(gid, trackIdx, seg.Index, multiTrack, flavor)
		if err != nil {
			return total, err
		}
		raw, err := root.ReadFile(sDest)
		if err != nil {
			return total, err
		}
		chunk := merger.MergeSegment(raw)
		if len(chunk) > 0 {
			if err := writeAll(dst, chunk); err != nil {
				return total, err
			}
			total += int64(len(chunk))
		}
	}
	if tail := merger.Finalize(); len(tail) > 0 {
		if err := writeAll(dst, tail); err != nil {
			return total, err
		}
		total += int64(len(tail))
	}
	return total, nil
}

func copyScopedFile(
	ctx context.Context,
	root ports.RootHandle,
	srcDest pathalg.LocalRootedDest,
	dst io.Writer,
	buf []byte,
) (int64, error) {
	rc, err := root.OpenRead(srcDest)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rc.Close() }()

	var copied int64
	for {
		if err := ctx.Err(); err != nil {
			return copied, err
		}
		n, rErr := rc.Read(buf)
		if n > 0 {
			if wErr := writeAll(dst, buf[:n]); wErr != nil {
				return copied, wErr
			}
			copied += int64(n)
		}
		if errors.Is(rErr, io.EOF) {
			return copied, nil
		}
		if rErr != nil {
			return copied, rErr
		}
	}
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func ensureParentDirs(fs ports.ScopedRootFS, workDir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	dirSegs := dest.DirSegments()
	if len(dirSegs) == 0 {
		return nil
	}
	parentDest, err := pathalg.LocalRootedDestFromComponentsFor(dest.Flavor(), dirSegs...)
	if err != nil {
		return err
	}
	return fs.WithRoot(workDir, func(root ports.RootHandle) error {
		return root.MkdirAll(parentDest, defaultDirPerm)
	})
}

func syncParentDirInRoot(root ports.RootHandle, dest pathalg.LocalRootedDest) error {
	dirSegs := dest.DirSegments()
	if len(dirSegs) == 0 {
		return root.SyncDir(algebraic.None[pathalg.LocalRootedDest]())
	}
	parentDest, err := pathalg.LocalRootedDestFromComponentsFor(dest.Flavor(), dirSegs...)
	if err != nil {
		return err
	}
	return root.SyncDir(algebraic.Some(parentDest))
}

func syncPartDirectories(fs ports.ScopedRootFS, workDir pathalg.LocalDir, partDests []pathalg.LocalRootedDest) error {
	seen := make(map[string]struct{})
	var subdirs []pathalg.LocalRootedDest
	for _, dest := range partDests {
		dirSegs := dest.DirSegments()
		if len(dirSegs) == 0 {
			continue
		}
		parentDest, err := pathalg.LocalRootedDestFromComponentsFor(dest.Flavor(), dirSegs...)
		if err != nil {
			return err
		}
		key := parentDest.SlashPath()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		subdirs = append(subdirs, parentDest)
	}
	return fs.WithRoot(workDir, func(root ports.RootHandle) error {
		for _, sub := range subdirs {
			if err := root.SyncDir(algebraic.Some(sub)); err != nil {
				return err
			}
		}
		return root.SyncDir(algebraic.None[pathalg.LocalRootedDest]())
	})
}
