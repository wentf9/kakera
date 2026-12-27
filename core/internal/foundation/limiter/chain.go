package limiter

import (
	"context"
	"slices"
)

//kakera:opaque
//kakera:failclosed
type Chain struct {
	buckets     []*Bucket
	initialized bool
}

func NewChain(buckets ...*Bucket) (*Chain, error) {
	unique := make([]*Bucket, 0, len(buckets))
	for _, b := range buckets {
		if b == nil {
			return nil, ErrNilBucket
		}
		if !b.IsValid() {
			return nil, ErrBucketNotInitialized
		}
		if !slices.Contains(unique, b) {
			unique = append(unique, b)
		}
	}
	return &Chain{
		buckets:     unique,
		initialized: true,
	}, nil
}

func (c *Chain) IsValid() bool {
	return c != nil && c.initialized
}

func (c *Chain) Len() int {
	if c == nil || !c.initialized {
		return 0
	}
	return len(c.buckets)
}

func (c *Chain) WaitN(ctx context.Context, n int64) error {
	if c == nil || !c.initialized {
		return ErrChainNotInitialized
	}
	if ctx == nil {
		return ErrNilContext
	}
	if n < 0 {
		return ErrInvalidAmount
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if n == 0 || len(c.buckets) == 0 {
		return nil
	}

	remaining := n
	var completed int64
	for remaining > 0 {
		step := c.nextChunkSize(remaining)
		for i, b := range c.buckets {
			if err := b.WaitN(ctx, step); err != nil {
				c.refundOnAbort(i, step, completed)
				return err
			}
		}
		remaining -= step
		completed += step
	}
	return nil
}

func (c *Chain) refundOnAbort(failedIdx int, step, completed int64) {
	for j := len(c.buckets) - 1; j >= 0; j-- {
		refundAmt := completed
		if j < failedIdx {
			refundAmt += step
		}
		if refundAmt > 0 {
			c.buckets[j].refund(refundAmt)
		}
	}
}

func (c *Chain) nextChunkSize(remaining int64) int64 {
	step := remaining
	for _, b := range c.buckets {
		burst, limited := b.activeBurst()
		if limited && burst < step {
			step = burst
		}
	}
	return max(int64(1), step)
}
