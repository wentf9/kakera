package automation

import (
	"errors"
	"io"
	"testing"
)

type eofWithBytesReader struct {
	data []byte
	done bool
}

func (r *eofWithBytesReader) Read(p []byte) (int, error) {
	if r.done || len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		r.done = true
		return n, io.EOF
	}
	return n, nil
}

func TestLatin1Reader_OneByteReadsPreserveTrailingBytesOnEOF(t *testing.T) {
	t.Parallel()
	// Single non-ASCII Latin-1 byte 0xE9 ('é') expands to 2 UTF-8 bytes [0xC3, 0xA9].
	// Reading with a 1-byte destination buffer when the underlying reader returns (1, io.EOF)
	// must NOT drop the trailing UTF-8 byte.
	lr := &latin1Reader{r: &eofWithBytesReader{data: []byte{0xE9, 0xFC, 0xF1}}}
	var out []byte
	buf := make([]byte, 1)
	for {
		n, err := lr.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("latin1Reader.Read: %v", err)
		}
	}
	if string(out) != "éüñ" {
		t.Fatalf("latin1Reader decoded %q (%x), want %q", string(out), out, "éüñ")
	}
}
