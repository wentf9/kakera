package sys

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	dnsHeaderSize          = 12
	dnsOffFlags            = 2
	dnsOffQDCount          = 4
	dnsRRFixedSize         = 10
	dnsQuestionTrailerSize = 4
	maxDNSMessageBytes     = 65535
	maxDNSLabelBytes       = 63
	maxDNSNameWireBytes    = 255
	maxDNSCompressionJumps = 64
	maxDNSCNAMEHops        = 16
	maxDNSInitialRecordCap = 64

	dnsFlagQR     uint16 = 0x8000
	dnsFlagTC     uint16 = 0x0200
	dnsFlagRD     uint16 = 0x0100
	dnsRCodeMask  uint16 = 0x000F
	dnsClassIN    uint16 = 1
	dnsTypeA      uint16 = 1
	dnsTypeCNAME  uint16 = 5
	dnsTypeAAAA   uint16 = 28
	dnsPointerTag byte   = 0xC0
	dnsRCodeOK    uint16 = 0
)

type dnsAddrRecord struct {
	owner string
	addr  netip.Addr
}

func encodeDNSQuery(host string, qtype uint16) ([]byte, error) {
	qname, err := encodeDNSName(host)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, dnsHeaderSize+len(qname)+dnsQuestionTrailerSize)
	// RFC 8484 §4.1: leave query ID 0x0000 for HTTP cacheability.
	binary.BigEndian.PutUint16(buf[dnsOffFlags:dnsOffFlags+2], dnsFlagRD)
	binary.BigEndian.PutUint16(buf[dnsOffQDCount:dnsOffQDCount+2], 1)
	copy(buf[dnsHeaderSize:], qname)
	qOff := dnsHeaderSize + len(qname)
	binary.BigEndian.PutUint16(buf[qOff:qOff+2], qtype)
	binary.BigEndian.PutUint16(buf[qOff+2:qOff+4], dnsClassIN)
	return buf, nil
}

func encodeDNSName(host string) ([]byte, error) {
	clean := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if clean == "" {
		return nil, fmt.Errorf("%w: empty DNS name", ErrMalformedDNSMessage)
	}
	labels := strings.Split(clean, ".")
	wire := make([]byte, 0, len(clean)+2)
	for _, label := range labels {
		if len(label) == 0 || len(label) > maxDNSLabelBytes {
			return nil, fmt.Errorf("%w: invalid DNS label length in %q", ErrMalformedDNSMessage, redact.Text(host))
		}
		wire = append(wire, byte(len(label)))
		wire = append(wire, label...)
	}
	wire = append(wire, 0)
	if len(wire) > maxDNSNameWireBytes {
		return nil, fmt.Errorf("%w: DNS name %q exceeds %d wire bytes", ErrMalformedDNSMessage, redact.Text(host), maxDNSNameWireBytes)
	}
	return wire, nil
}

func decodeDNSResponse(msg []byte, host string, qtype uint16) ([]netip.Addr, error) {
	qdCount, anCount, err := parseDNSHeader(msg)
	if err != nil {
		return nil, err
	}
	off, err := skipDNSQuestions(msg, dnsHeaderSize, qdCount)
	if err != nil {
		return nil, err
	}
	cnames, records, err := parseDNSAnswers(msg, off, anCount, qtype)
	if err != nil {
		return nil, err
	}
	chain, err := resolveCNAMEChain(normalizeDNSName(host), cnames)
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(records))
	for _, rec := range records {
		if chain[rec.owner] {
			out = append(out, rec.addr)
		}
	}
	return out, nil
}

func parseDNSHeader(msg []byte) (qdCount, anCount int, err error) {
	if len(msg) < dnsHeaderSize || len(msg) > maxDNSMessageBytes {
		return 0, 0, fmt.Errorf("%w: invalid message size %d", ErrMalformedDNSMessage, len(msg))
	}
	flags := binary.BigEndian.Uint16(msg[2:4])
	if flags&dnsFlagQR == 0 {
		return 0, 0, fmt.Errorf("%w: DNS message is not a response", ErrMalformedDNSMessage)
	}
	if flags&dnsFlagTC != 0 {
		return 0, 0, fmt.Errorf("%w: DNS response is truncated", ErrMalformedDNSMessage)
	}
	rcode := flags & dnsRCodeMask
	if rcode != dnsRCodeOK {
		return 0, 0, fmt.Errorf("%w: DNS response RCODE=%s (%d)", ErrDoHQueryFailed, dnsRCodeName(rcode), rcode)
	}
	qdCount = int(binary.BigEndian.Uint16(msg[4:6]))
	anCount = int(binary.BigEndian.Uint16(msg[6:8]))
	return qdCount, anCount, nil
}

func skipDNSQuestions(msg []byte, start, count int) (int, error) {
	off := start
	for range count {
		_, nextOff, err := decodeDNSName(msg, off)
		if err != nil {
			return 0, err
		}
		if nextOff+dnsQuestionTrailerSize > len(msg) {
			return 0, fmt.Errorf("%w: truncated DNS question section", ErrMalformedDNSMessage)
		}
		off = nextOff + dnsQuestionTrailerSize
	}
	return off, nil
}

func parseDNSAnswers(msg []byte, start, count int, qtype uint16) (map[string]string, []dnsAddrRecord, error) {
	off := start
	cnames := make(map[string]string)
	records := make([]dnsAddrRecord, 0, min(count, maxDNSInitialRecordCap))
	for range count {
		owner, nextOff, err := decodeDNSName(msg, off)
		if err != nil {
			return nil, nil, err
		}
		if nextOff+dnsRRFixedSize > len(msg) {
			return nil, nil, fmt.Errorf("%w: truncated DNS answer header", ErrMalformedDNSMessage)
		}
		rtype := binary.BigEndian.Uint16(msg[nextOff : nextOff+2])
		rclass := binary.BigEndian.Uint16(msg[nextOff+2 : nextOff+4])
		rdlen := int(binary.BigEndian.Uint16(msg[nextOff+8 : nextOff+10]))
		rdataStart := nextOff + dnsRRFixedSize
		rdataEnd := rdataStart + rdlen
		if rdataEnd > len(msg) {
			return nil, nil, fmt.Errorf("%w: DNS answer rdata exceeds message bounds", ErrMalformedDNSMessage)
		}
		off = rdataEnd
		if rclass != dnsClassIN {
			continue
		}
		if err := collectAnswerRecord(msg, normalizeDNSName(owner), rtype, rdataStart, rdataEnd, qtype, cnames, &records); err != nil {
			return nil, nil, err
		}
	}
	return cnames, records, nil
}

func collectAnswerRecord(
	msg []byte,
	owner string,
	rtype uint16,
	rdataStart, rdataEnd int,
	qtype uint16,
	cnames map[string]string,
	records *[]dnsAddrRecord,
) error {
	rdlen := rdataEnd - rdataStart
	switch rtype {
	case dnsTypeCNAME:
		target, nextOff, err := decodeDNSName(msg, rdataStart)
		if err != nil {
			return err
		}
		if nextOff != rdataEnd {
			return fmt.Errorf("%w: CNAME rdata length mismatch", ErrMalformedDNSMessage)
		}
		cnames[owner] = normalizeDNSName(target)
	case dnsTypeA:
		if rdlen != 4 {
			return fmt.Errorf("%w: invalid A record length %d", ErrMalformedDNSMessage, rdlen)
		}
		if qtype == dnsTypeA {
			var b4 [4]byte
			copy(b4[:], msg[rdataStart:rdataEnd])
			*records = append(*records, dnsAddrRecord{owner: owner, addr: netip.AddrFrom4(b4)})
		}
	case dnsTypeAAAA:
		if rdlen != 16 {
			return fmt.Errorf("%w: invalid AAAA record length %d", ErrMalformedDNSMessage, rdlen)
		}
		if qtype == dnsTypeAAAA {
			var b16 [16]byte
			copy(b16[:], msg[rdataStart:rdataEnd])
			*records = append(*records, dnsAddrRecord{owner: owner, addr: netip.AddrFrom16(b16).Unmap()})
		}
	}
	return nil
}

func resolveCNAMEChain(start string, cnames map[string]string) (map[string]bool, error) {
	chain := map[string]bool{start: true}
	cur := start
	for range maxDNSCNAMEHops {
		next, ok := cnames[cur]
		if !ok {
			return chain, nil
		}
		if chain[next] {
			return nil, fmt.Errorf("%w: CNAME loop detected", ErrMalformedDNSMessage)
		}
		chain[next] = true
		cur = next
	}
	if _, stillHasNext := cnames[cur]; stillHasNext {
		return nil, fmt.Errorf("%w: CNAME chain exceeds %d hops", ErrMalformedDNSMessage, maxDNSCNAMEHops)
	}
	return chain, nil
}

func decodeDNSName(msg []byte, start int) (string, int, error) {
	if start < 0 || start >= len(msg) {
		return "", 0, fmt.Errorf("%w: DNS name offset %d out of bounds", ErrMalformedDNSMessage, start)
	}
	var (
		off          = start
		nextOff      = 0
		jumped       = false
		jumps        = 0
		totalWireLen = 0
		visited      = make(map[int]bool)
		labels       []string
	)
	for {
		if off >= len(msg) {
			return "", 0, fmt.Errorf("%w: truncated DNS name", ErrMalformedDNSMessage)
		}
		b := msg[off]
		if b == 0 {
			if !jumped {
				nextOff = off + 1
			}
			return strings.Join(labels, "."), nextOff, nil
		}
		if b&dnsPointerTag == dnsPointerTag {
			ptr, err := followCompressionPointer(msg, off, visited, &jumps)
			if err != nil {
				return "", 0, err
			}
			if !jumped {
				nextOff = off + 2
				jumped = true
			}
			off = ptr
			continue
		}
		label, advOff, err := readDNSLabel(msg, off, visited, &totalWireLen)
		if err != nil {
			return "", 0, err
		}
		labels = append(labels, label)
		off = advOff
	}
}

func readDNSLabel(msg []byte, off int, visited map[int]bool, totalWireLen *int) (string, int, error) {
	b := msg[off]
	if b&dnsPointerTag != 0 {
		return "", 0, fmt.Errorf("%w: unsupported DNS label prefix 0x%02x", ErrMalformedDNSMessage, b)
	}
	if visited[off] {
		return "", 0, fmt.Errorf("%w: DNS compression pointer loop", ErrMalformedDNSMessage)
	}
	visited[off] = true

	labelLen := int(b)
	if off+1+labelLen > len(msg) {
		return "", 0, fmt.Errorf("%w: truncated DNS label", ErrMalformedDNSMessage)
	}
	*totalWireLen += 1 + labelLen
	if *totalWireLen >= maxDNSNameWireBytes {
		return "", 0, fmt.Errorf("%w: DNS name exceeds %d wire bytes", ErrMalformedDNSMessage, maxDNSNameWireBytes)
	}
	return string(msg[off+1 : off+1+labelLen]), off + 1 + labelLen, nil
}

func followCompressionPointer(msg []byte, off int, visited map[int]bool, jumps *int) (int, error) {
	if off+1 >= len(msg) {
		return 0, fmt.Errorf("%w: truncated DNS compression pointer", ErrMalformedDNSMessage)
	}
	if visited[off] {
		return 0, fmt.Errorf("%w: DNS compression pointer loop", ErrMalformedDNSMessage)
	}
	visited[off] = true

	ptr := int(msg[off]&^dnsPointerTag)<<8 | int(msg[off+1])
	if ptr < dnsHeaderSize || ptr >= len(msg) {
		return 0, fmt.Errorf("%w: DNS compression pointer %d out of bounds", ErrMalformedDNSMessage, ptr)
	}
	if visited[ptr] {
		return 0, fmt.Errorf("%w: DNS compression pointer loop", ErrMalformedDNSMessage)
	}
	*jumps++
	if *jumps > maxDNSCompressionJumps {
		return 0, fmt.Errorf("%w: excessive DNS compression pointer jumps", ErrMalformedDNSMessage)
	}
	return ptr, nil
}

func normalizeDNSName(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

func dnsRCodeName(rcode uint16) string {
	switch rcode {
	case 1:
		return "FORMERR"
	case 2:
		return "SERVFAIL"
	case 3:
		return "NXDOMAIN"
	case 4:
		return "NOTIMP"
	case 5:
		return "REFUSED"
	default:
		return "ERROR"
	}
}
