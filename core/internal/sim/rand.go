package sim

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

var _ ports.Entropy = (*SeededRand)(nil)

const (
	pcgStreamXor      uint64 = 0x9e3779b97f4a7c15
	splitMixMul1      uint64 = 0xbf58476d1ce4e5b9
	splitMixMul2      uint64 = 0x94d049bb133111eb
	hashChunkBufBytes        = 64 * 1024
)

type SeededRand struct {
	seed uint64
	mu   sync.Mutex
	rng  *rand.Rand
}

func NewSeededRand(seed uint64) *SeededRand {
	return &SeededRand{
		seed: seed,
		rng:  rand.New(rand.NewPCG(seed, seed^pcgStreamXor)),
	}
}

func (r *SeededRand) Seed() uint64 {
	if r == nil {
		return 0
	}
	return r.seed
}

func (r *SeededRand) Derive(salt uint64) *SeededRand {
	var base uint64
	if r != nil {
		base = r.seed
	}
	return NewSeededRand(splitMix64(base ^ splitMix64(salt)))
}

func (r *SeededRand) Read(p []byte) (int, error) {
	if r == nil || r.rng == nil {
		return 0, ports.ErrInvalidArgument
	}
	if len(p) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	i := 0
	for len(p)-i >= 8 {
		binary.LittleEndian.PutUint64(p[i:i+8], r.rng.Uint64())
		i += 8
	}
	if rem := len(p) - i; rem > 0 {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], r.rng.Uint64())
		copy(p[i:], buf[:rem])
	}
	return len(p), nil
}

func (r *SeededRand) Uint64() uint64 {
	if r == nil || r.rng == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rng.Uint64()
}

func (r *SeededRand) IntN(n int) int {
	if r == nil || r.rng == nil || n <= 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rng.IntN(n)
}

func (r *SeededRand) Int64N(n int64) int64 {
	if r == nil || r.rng == nil || n <= 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rng.Int64N(n)
}

func (r *SeededRand) Float64() float64 {
	if r == nil || r.rng == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rng.Float64()
}

func (r *SeededRand) Perm(n int) []int {
	if r == nil || r.rng == nil || n <= 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rng.Perm(n)
}

func (r *SeededRand) Bool() bool {
	return r.Uint64()&1 == 1
}

func (r *SeededRand) Chance(p float64) bool {
	if math.IsNaN(p) || p <= 0 {
		return false
	}
	if p >= 1 {
		return true
	}
	return r.Float64() < p
}

func (r *SeededRand) DurationRange(minDur, maxDur time.Duration) time.Duration {
	if maxDur <= minDur {
		return minDur
	}
	span := int64(maxDur - minDur)
	if span == math.MaxInt64 {
		return minDur + time.Duration(r.Int64N(span))
	}
	return minDur + time.Duration(r.Int64N(span+1))
}

func splitMix64(z uint64) uint64 {
	z += pcgStreamXor
	z = (z ^ (z >> 30)) * splitMixMul1
	z = (z ^ (z >> 27)) * splitMixMul2
	return z ^ (z >> 31)
}

func deterministicWord(base, blockIdx uint64) uint64 {
	return splitMix64(base + blockIdx*pcgStreamXor)
}

func DeterministicByteAt(seed uint64, offset int64) byte {
	if offset < 0 {
		return 0
	}
	uoff := uint64(offset)
	w := deterministicWord(splitMix64(seed), uoff>>3)
	return byte(w >> ((uoff & 7) * 8))
}

func FillDeterministic(seed uint64, offset int64, dst []byte) {
	if offset < 0 || len(dst) == 0 {
		return
	}
	base := splitMix64(seed)
	uoff := uint64(offset)
	pos := 0

	if rem := int(uoff & 7); rem != 0 {
		w := deterministicWord(base, uoff>>3)
		for shift := rem; shift < 8 && pos < len(dst); shift++ {
			dst[pos] = byte(w >> (shift * 8))
			pos++
			uoff++
		}
	}

	blk := uoff >> 3
	for len(dst)-pos >= 8 {
		binary.LittleEndian.PutUint64(dst[pos:pos+8], deterministicWord(base, blk))
		pos += 8
		blk++
	}

	if tail := len(dst) - pos; tail > 0 {
		w := deterministicWord(base, blk)
		for i := range tail {
			dst[pos+i] = byte(w >> (i * 8))
		}
	}
}

func DeterministicSHA256(seed uint64, total int64) [32]byte {
	h := sha256.New()
	if total > 0 {
		var buf [hashChunkBufBytes]byte
		var off int64
		for off < total {
			n := int(min(int64(len(buf)), total-off))
			FillDeterministic(seed, off, buf[:n])
			_, _ = h.Write(buf[:n])
			off += int64(n)
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func VerifyDeterministicBytes(seed uint64, offset int64, data []byte) (mismatchOffset int64, ok bool) {
	if offset < 0 {
		return offset, false
	}
	var buf [4096]byte
	pos := 0
	for pos < len(data) {
		n := min(len(buf), len(data)-pos)
		FillDeterministic(seed, offset+int64(pos), buf[:n])
		for i := range n {
			if data[pos+i] != buf[i] {
				return offset + int64(pos+i), false
			}
		}
		pos += n
	}
	return -1, true
}
