package option

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding"
	"encoding/hex"
	"fmt"
	"hash"
	"strings"
)

var (
	_ encoding.TextAppender    = Checksum{}
	_ encoding.TextMarshaler   = Checksum{}
	_ encoding.TextUnmarshaler = (*Checksum)(nil)
)

//kakera:failclosed
type ChecksumAlgorithm uint8

const (
	ChecksumAlgorithmInvalid ChecksumAlgorithm = iota
	ChecksumMD5
	ChecksumSHA1
	ChecksumSHA256
	ChecksumSHA224
	ChecksumSHA384
	ChecksumSHA512
)

func (a ChecksumAlgorithm) IsValid() bool {
	return a >= ChecksumMD5 && a <= ChecksumSHA512
}

func (a ChecksumAlgorithm) String() string {
	switch a {
	case ChecksumMD5:
		return "md5"
	case ChecksumSHA1:
		return "sha-1"
	case ChecksumSHA256:
		return "sha-256"
	case ChecksumSHA224:
		return "sha-224"
	case ChecksumSHA384:
		return "sha-384"
	case ChecksumSHA512:
		return "sha-512"
	default:
		return "invalid"
	}
}

func (a ChecksumAlgorithm) DigestSize() int {
	switch a {
	case ChecksumMD5:
		return md5.Size
	case ChecksumSHA1:
		return sha1.Size
	case ChecksumSHA256:
		return sha256.Size
	case ChecksumSHA224:
		return sha256.Size224
	case ChecksumSHA384:
		return sha512.Size384
	case ChecksumSHA512:
		return sha512.Size
	default:
		return 0
	}
}

func parseChecksumAlgorithm(raw string) ChecksumAlgorithm {
	switch strings.ToLower(raw) {
	case "md5":
		return ChecksumMD5
	case "sha-1", "sha1":
		return ChecksumSHA1
	case "sha-224", "sha224":
		return ChecksumSHA224
	case "sha-256", "sha256":
		return ChecksumSHA256
	case "sha-384", "sha384":
		return ChecksumSHA384
	case "sha-512", "sha512":
		return ChecksumSHA512
	default:
		return ChecksumAlgorithmInvalid
	}
}

//kakera:opaque
//kakera:failclosed
type Checksum struct {
	algo   ChecksumAlgorithm
	digest string
}

func ParseChecksum(raw string) (Checksum, error) {
	algoRaw, hexRaw, ok := strings.Cut(raw, "=")
	if !ok {
		return Checksum{}, fmt.Errorf("%w: missing '=' separator", ErrInvalidChecksum)
	}
	algo := parseChecksumAlgorithm(algoRaw)
	if !algo.IsValid() {
		return Checksum{}, fmt.Errorf("%w: unsupported algorithm %q", ErrInvalidChecksum, algoRaw)
	}
	if len(hexRaw) != algo.DigestSize()*2 {
		return Checksum{}, fmt.Errorf("%w: %s digest must be %d hex characters, got %d",
			ErrInvalidChecksum, algo, algo.DigestSize()*2, len(hexRaw))
	}
	digest, err := hex.DecodeString(hexRaw)
	if err != nil {
		return Checksum{}, fmt.Errorf("%w: %w", ErrInvalidChecksum, err)
	}
	return Checksum{algo: algo, digest: string(digest)}, nil
}

func (c Checksum) IsValid() bool {
	return c.algo.IsValid() && len(c.digest) == c.algo.DigestSize()
}

func (c Checksum) Algorithm() ChecksumAlgorithm {
	return c.algo
}

func (c Checksum) HexDigest() string {
	if !c.IsValid() {
		return ""
	}
	return hex.EncodeToString([]byte(c.digest))
}

func (c Checksum) String() string {
	if !c.IsValid() {
		return ""
	}
	return c.algo.String() + "=" + c.HexDigest()
}

func (c Checksum) Equal(other Checksum) bool {
	return c.IsValid() && c.algo == other.algo && c.digest == other.digest
}

func (c Checksum) NewHasher() (hash.Hash, error) {
	if !c.IsValid() {
		return nil, ErrInvalidChecksum
	}
	switch c.algo {
	case ChecksumMD5:
		return md5.New(), nil
	case ChecksumSHA1:
		return sha1.New(), nil
	case ChecksumSHA224:
		return sha256.New224(), nil
	case ChecksumSHA256:
		return sha256.New(), nil
	case ChecksumSHA384:
		return sha512.New384(), nil
	case ChecksumSHA512:
		return sha512.New(), nil
	default:
		return nil, ErrInvalidChecksum
	}
}

func (c Checksum) Matches(sum []byte) bool {
	if !c.IsValid() {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.digest), sum) == 1
}

func (c Checksum) AppendText(b []byte) ([]byte, error) {
	if !c.IsValid() {
		return b, ErrInvalidChecksum
	}
	return append(b, c.String()...), nil
}

func (c Checksum) MarshalText() ([]byte, error) {
	return c.AppendText(nil)
}

func (c *Checksum) UnmarshalText(text []byte) error {
	if c == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseChecksum(string(text))
	*c = parsed
	return err
}
