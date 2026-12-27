package disk

import (
	"fmt"
	"sync"

	"github.com/wentf9/kakera/core/ports"
)

const DefaultBlockSize = 512 << 10

//kakera:opaque
//kakera:failclosed
type Block struct {
	initialized bool
	inUse       bool
	buf         []byte
}

func (b *Block) IsValid() bool {
	return b != nil && b.initialized && b.inUse
}

func (b *Block) Bytes() []byte {
	if !b.IsValid() {
		return nil
	}
	return b.buf
}

func (b *Block) Len() int {
	if !b.IsValid() {
		return 0
	}
	return len(b.buf)
}

func (b *Block) Cap() int {
	if !b.IsValid() {
		return 0
	}
	return cap(b.buf)
}

func (b *Block) Remaining() int {
	if !b.IsValid() {
		return 0
	}
	return cap(b.buf) - len(b.buf)
}

func (b *Block) Append(p []byte) int {
	if !b.IsValid() || len(p) == 0 {
		return 0
	}
	rem := cap(b.buf) - len(b.buf)
	if rem <= 0 {
		return 0
	}
	take := min(len(p), rem)
	curLen := len(b.buf)
	b.buf = b.buf[:curLen+take]
	copy(b.buf[curLen:], p[:take])
	return take
}

func (b *Block) Reset() {
	if !b.IsValid() {
		return
	}
	b.buf = b.buf[:0]
}

//kakera:opaque
//kakera:failclosed
type BlockPool struct {
	initialized bool
	blockSize   int
	pool        sync.Pool
}

func NewBlockPool(blockSize int) (*BlockPool, error) {
	if blockSize < 0 {
		return nil, fmt.Errorf("%w: block size must be >= 0, got %d", ports.ErrInvalidArgument, blockSize)
	}
	if blockSize == 0 {
		blockSize = DefaultBlockSize
	}
	size := blockSize
	p := &BlockPool{
		initialized: true,
		blockSize:   size,
	}
	p.pool = sync.Pool{
		New: func() any {
			return &Block{
				initialized: true,
				buf:         make([]byte, 0, size),
			}
		},
	}
	return p, nil
}

func (p *BlockPool) IsValid() bool {
	return p != nil && p.initialized
}

func (p *BlockPool) BlockSize() int {
	if !p.IsValid() {
		return 0
	}
	return p.blockSize
}

func (p *BlockPool) Get() *Block {
	if !p.IsValid() {
		return nil
	}
	blk, ok := p.pool.Get().(*Block)
	if !ok || blk == nil || cap(blk.buf) != p.blockSize {
		blk = &Block{
			initialized: true,
			buf:         make([]byte, 0, p.blockSize),
		}
	}
	blk.initialized = true
	blk.inUse = true
	blk.buf = blk.buf[:0]
	return blk
}

func (p *BlockPool) Put(b *Block) {
	if !p.IsValid() || b == nil || !b.initialized || !b.inUse || cap(b.buf) != p.blockSize {
		return
	}
	b.inUse = false
	b.buf = b.buf[:0]
	p.pool.Put(b)
}
