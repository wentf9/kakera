package automation

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	relocatePieceHashBytes    = 20
	relocatePieceReadBufBytes = 64 << 10
	relocateMaxOpenPieceFiles = 16
)

type torrentFileSpan struct {
	fileIdx int
	start   int64
	end     int64
	padding bool
}

type btPieceVerifyPlan struct {
	meta   task.TorrentMeta
	spans  []torrentFileSpan
	pieces []int
	total  int64
}

func buildBTPiecePlan(t *task.Task, mode RelocateVerifyMode) (btPieceVerifyPlan, error) {
	if t == nil || t.Protocol != task.ProtocolBitTorrent || len(t.MetaBlob) == 0 {
		return btPieceVerifyPlan{}, ErrNotFound
	}
	meta, err := task.ParseTorrentMeta(t.MetaBlob)
	if err != nil {
		return btPieceVerifyPlan{}, err
	}
	if meta.PieceLength <= 0 || len(meta.Pieces) < relocatePieceHashBytes || len(meta.Files) != len(t.Files) {
		return btPieceVerifyPlan{}, ErrNotFound
	}
	if ih, ok := t.InfoHash.Get(); ok && ih.IsValid() && ih.Version() == 1 && !ih.Equal(meta.InfoHash) {
		return btPieceVerifyPlan{}, ErrNotFound
	}
	spans, total, ok := buildTorrentFileSpans(meta, t.Files)
	if !ok || total <= 0 {
		return btPieceVerifyPlan{}, ErrNotFound
	}
	numPieces := len(meta.Pieces) / relocatePieceHashBytes
	var pieces []int
	if mode == RelocateVerifyModeFullHash {
		pieces = collectAllVerifiablePieces(spans, meta.PieceLength, total, numPieces, t.Files)
	} else {
		pieces = collectQuickVerifiablePieces(spans, meta.PieceLength, total, numPieces, t.Files)
	}
	if len(pieces) == 0 {
		return btPieceVerifyPlan{}, ErrNotFound
	}
	return btPieceVerifyPlan{meta: meta, spans: spans, pieces: pieces, total: total}, nil
}

func buildTorrentFileSpans(meta task.TorrentMeta, files []task.TaskFile) ([]torrentFileSpan, int64, bool) {
	spans := make([]torrentFileSpan, 0, len(meta.Files))
	var cursor int64
	for i, fm := range meta.Files {
		if fm.Length < 0 || files[i].Length != fm.Length || fm.Length > math.MaxInt64-cursor {
			return nil, 0, false
		}
		spans = append(spans, torrentFileSpan{
			fileIdx: i,
			start:   cursor,
			end:     cursor + fm.Length,
			padding: fm.Padding,
		})
		cursor += fm.Length
	}
	return spans, cursor, true
}

func collectQuickVerifiablePieces(spans []torrentFileSpan, pieceLen, total int64, numPieces int, files []task.TaskFile) []int {
	seen := make(map[int]struct{})
	for _, sp := range spans {
		if sp.padding || !files[sp.fileIdx].Selected || sp.end <= sp.start {
			continue
		}
		firstP := int(sp.start / pieceLen)
		lastP := min(int((sp.end-1)/pieceLen), numPieces-1)
		for p := firstP; p <= lastP; p++ {
			if isPieceVerifiable(spans, p, pieceLen, total, files) {
				seen[p] = struct{}{}
				break
			}
		}
		for p := lastP; p >= firstP; p-- {
			if isPieceVerifiable(spans, p, pieceLen, total, files) {
				seen[p] = struct{}{}
				break
			}
		}
	}
	return sortedIntKeys(seen)
}

func collectAllVerifiablePieces(spans []torrentFileSpan, pieceLen, total int64, numPieces int, files []task.TaskFile) []int {
	var out []int
	for p := range numPieces {
		if isPieceVerifiable(spans, p, pieceLen, total, files) {
			out = append(out, p)
		}
	}
	return out
}

func isPieceVerifiable(spans []torrentFileSpan, pieceIdx int, pieceLen, total int64, files []task.TaskFile) bool {
	pStart := int64(pieceIdx) * pieceLen
	pEnd := min(pStart+pieceLen, total)
	if pStart >= pEnd {
		return false
	}
	first := findFirstOverlappingSpan(spans, pStart)
	hasSelected := false
	for i := first; i < len(spans) && spans[i].start < pEnd; i++ {
		sp := spans[i]
		if sp.end <= sp.start || sp.end <= pStart || sp.padding {
			continue
		}
		if !files[sp.fileIdx].Selected {
			return false
		}
		hasSelected = true
	}
	return hasSelected
}

func findFirstOverlappingSpan(spans []torrentFileSpan, offset int64) int {
	lo, hi := 0, len(spans)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if spans[mid].end <= offset {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func sortedIntKeys(m map[int]struct{}) []int {
	if len(m) == 0 {
		return nil
	}
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

type pieceFilePool struct {
	rfs     RelocateFS
	candDir pathalg.LocalDir
	files   []task.TaskFile
	open    map[int]ports.RandomAccessFile
	order   []int
}

func (p *pieceFilePool) get(fileIdx int) (ports.RandomAccessFile, error) {
	if raf, ok := p.open[fileIdx]; ok {
		return raf, nil
	}
	if len(p.open) >= relocateMaxOpenPieceFiles && len(p.order) > 0 {
		evictIdx := p.order[0]
		p.order = p.order[1:]
		if old, ok := p.open[evictIdx]; ok {
			delete(p.open, evictIdx)
			if cerr := old.Close(); cerr != nil {
				return nil, cerr
			}
		}
	}
	raf, err := p.rfs.OpenRandomAccessReadOnly(p.candDir, p.files[fileIdx].RelPath)
	if err != nil {
		return nil, err
	}
	p.open[fileIdx] = raf
	p.order = append(p.order, fileIdx)
	return raf, nil
}

func (p *pieceFilePool) releaseEnded(spans []torrentFileSpan, pStart int64) error {
	kept := p.order[:0]
	for _, idx := range p.order {
		if spans[idx].end <= pStart {
			if raf, ok := p.open[idx]; ok {
				delete(p.open, idx)
				if cerr := raf.Close(); cerr != nil {
					return cerr
				}
			}
			continue
		}
		kept = append(kept, idx)
	}
	p.order = kept
	return nil
}

func (p *pieceFilePool) closeAll() error {
	var firstErr error
	for idx, raf := range p.open {
		delete(p.open, idx)
		if cerr := raf.Close(); cerr != nil && firstErr == nil {
			firstErr = cerr
		}
	}
	p.order = nil
	return firstErr
}

func verifyBTPiecePlan(
	ctx context.Context,
	rfs RelocateFS,
	t *task.Task,
	candDir pathalg.LocalDir,
	plan btPieceVerifyPlan,
) (failReason, failedFile string, fatalErr error) {
	pool := &pieceFilePool{
		rfs:     rfs,
		candDir: candDir,
		files:   t.Files,
		open:    make(map[int]ports.RandomAccessFile, min(len(t.Files), relocateMaxOpenPieceFiles)),
	}
	defer func() {
		if cerr := pool.closeAll(); cerr != nil && fatalErr == nil {
			if failReason == "" {
				failReason = "fs_close_error"
			}
			fatalErr = cerr
		}
	}()
	readBuf := make([]byte, relocatePieceReadBufBytes)
	zeroBuf := make([]byte, relocatePieceReadBufBytes)
	for _, pIdx := range plan.pieces {
		if err := ctx.Err(); err != nil {
			return "context_canceled", "", err
		}
		pStart := int64(pIdx) * plan.meta.PieceLength
		if cerr := pool.releaseEnded(plan.spans, pStart); cerr != nil {
			return "fs_close_error", "", cerr
		}
		reason, fpath, ferr := verifySingleBTPiece(ctx, pool, plan, pIdx, readBuf, zeroBuf)
		if ferr != nil || reason != "" {
			return reason, fpath, ferr
		}
	}
	return "", "", nil
}

func verifySingleBTPiece(
	ctx context.Context,
	pool *pieceFilePool,
	plan btPieceVerifyPlan,
	pieceIdx int,
	readBuf, zeroBuf []byte,
) (string, string, error) {
	expected, ok := plan.meta.PieceHash(pieceIdx)
	if !ok {
		return "invalid_piece_index", "", nil
	}
	pStart := int64(pieceIdx) * plan.meta.PieceLength
	pEnd := min(pStart+plan.meta.PieceLength, plan.total)
	hasher := sha1.New()
	firstFile := ""
	for i := findFirstOverlappingSpan(plan.spans, pStart); i < len(plan.spans) && plan.spans[i].start < pEnd; i++ {
		sp := plan.spans[i]
		if sp.end <= sp.start || sp.end <= pStart {
			continue
		}
		ovStart := max(pStart, sp.start)
		rem := min(pEnd, sp.end) - ovStart
		if sp.padding {
			if err := hashPaddingZeros(ctx, hasher, zeroBuf, rem); err != nil {
				return "context_canceled", "", err
			}
			continue
		}
		rel := pool.files[sp.fileIdx].RelPath.SlashPath()
		if firstFile == "" {
			firstFile = rel
		}
		reason, ferr := hashFileSlice(ctx, pool, sp.fileIdx, ovStart-sp.start, rem, readBuf, hasher)
		if ferr != nil || reason != "" {
			return reason, rel, ferr
		}
	}
	var actual [relocatePieceHashBytes]byte
	hasher.Sum(actual[:0])
	if actual != expected {
		return fmt.Sprintf("piece_hash_mismatch:%d", pieceIdx), firstFile, nil
	}
	return "", "", nil
}

func hashPaddingZeros(ctx context.Context, w io.Writer, zeroBuf []byte, rem int64) error {
	for rem > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := min(rem, int64(len(zeroBuf)))
		if _, err := w.Write(zeroBuf[:chunk]); err != nil {
			return err
		}
		rem -= chunk
	}
	return nil
}

func hashFileSlice(
	ctx context.Context,
	pool *pieceFilePool,
	fileIdx int,
	off, rem int64,
	readBuf []byte,
	w io.Writer,
) (string, error) {
	raf, err := pool.get(fileIdx)
	if err != nil {
		if ctx.Err() != nil {
			return "context_canceled", ctx.Err()
		}
		if kind, nonFatal := classifyRelocateCandidateFSErr(err); nonFatal {
			return kind, nil
		}
		return "piece_open_error", err
	}
	for rem > 0 {
		if err := ctx.Err(); err != nil {
			return "context_canceled", err
		}
		want := int(min(rem, int64(len(readBuf))))
		n, rerr := raf.ReadAt(readBuf[:want], off)
		if n > 0 {
			if _, werr := w.Write(readBuf[:n]); werr != nil {
				return "hash_write_error", werr
			}
			off += int64(n)
			rem -= int64(n)
		} else if rerr == nil {
			return "piece_short_read", nil
		}
		if rerr != nil {
			reason, fatal, done := classifyPieceReadErr(rerr, rem)
			if done {
				break
			}
			return reason, fatal
		}
	}
	return "", nil
}

func classifyPieceReadErr(rerr error, rem int64) (string, error, bool) {
	if errors.Is(rerr, io.EOF) {
		if rem == 0 {
			return "", nil, true
		}
		return "piece_short_read", nil, false
	}
	if kind, nonFatal := classifyRelocateCandidateFSErr(rerr); nonFatal {
		return kind, nil, false
	}
	return "piece_read_error", rerr, false
}
