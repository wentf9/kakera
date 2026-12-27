package ports

import (
	"context"
	"io"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
)

type FetchOptions struct {
	Headers              map[string][]string
	UserAgent            string
	Referer              string
	ProxyOverride        algebraic.Option[option.ProxyOverride]
	ExpectedETag         string
	ExpectedLastModified string
	// ExpectedTotalLength enforces resource total-length consistency across ranged
	// and full-body FetchRange responses when > 0; values <= 0 disable the check
	// so the zero value remains backward-compatible with existing callers and mocks.
	ExpectedTotalLength int64
	ConnectTimeout      algebraic.Duration
	RequestTimeout      algebraic.Duration
	SkipVerifyTLS       bool
	MaxRedirects        int
}

func (o FetchOptions) Clone() FetchOptions {
	out := o
	if o.Headers != nil {
		cp := make(map[string][]string, len(o.Headers))
		for k, vals := range o.Headers {
			if vals == nil {
				cp[k] = nil
				continue
			}
			cp[k] = slices.Clone(vals)
		}
		out.Headers = cp
	}
	return out
}

func (o FetchOptions) Redacted() FetchOptions {
	out := o.Clone()
	out.Headers = redact.Headers(o.Headers)
	if out.Referer != "" {
		out.Referer = redact.URL(out.Referer)
	}
	if po, ok := out.ProxyOverride.Get(); ok {
		out.ProxyOverride = algebraic.Some(po.Redacted())
	}
	return out
}

type ResourceMeta struct {
	FinalURI          string
	ContentLength     int64
	AcceptRanges      bool
	ETag              string
	LastModified      string
	SuggestedFileName string
	ContentType       string
}

type RangeFetcher interface {
	Probe(ctx context.Context, uris []string, opts FetchOptions) (ResourceMeta, error)
	// FetchRange reads half-open [start, end), or [start, EOF) when end < 0.
	// Validator mismatches (412, If-Range 200 fallback, header drift, ExpectedTotalLength drift) MUST return ErrSourceChanged before ErrUnsupportedRange so workers never stitch mixed versions.
	FetchRange(ctx context.Context, uri string, start, end int64, opts FetchOptions) (io.ReadCloser, error)
}

type AckFlushedFunc func(offset, length int64)

type DiskSink interface {
	Submit(ctx context.Context, offset int64, data []byte) error
	// Sync fsyncs previously AckFlushed bytes without draining buffered writes or stalling Submit (unlike FlushAndSync).
	Sync(ctx context.Context) error
	FlushAndSync(ctx context.Context) error
	Close() error
}

type DiskSinkConfig struct {
	Dir          pathalg.LocalDir
	Dest         pathalg.LocalRootedDest
	TotalLength  int64
	Preallocate  bool
	OnAckFlushed AckFlushedFunc
}

type DiskSinkFactory interface {
	OpenSink(ctx context.Context, cfg DiskSinkConfig) (DiskSink, error)
}

type ReadableDiskSink interface {
	DiskSink
	Flush(ctx context.Context) error
	ReadAt(ctx context.Context, dst []byte, off int64) (int, error)
	Size(ctx context.Context) (int64, error)
}
