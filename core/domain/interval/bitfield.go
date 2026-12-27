package interval

import "encoding/hex"

func ProjectBitfield(total int64, set Set) (hexStr string, pieceLen int64, numPieces int) {
	if total <= 0 {
		return "", 0, 0
	}
	pieceLen = DefaultBitfieldPieceLength
	for ceilDivPositive(total, pieceLen) > MaxBitfieldPieces {
		pieceLen <<= 1
	}
	numPieces = int(ceilDivPositive(total, pieceLen))
	buf := make([]byte, (numPieces+7)/8)
	for i := range numPieces {
		pStart := int64(i) * pieceLen
		pEnd := total
		if total-pStart >= pieceLen {
			pEnd = pStart + pieceLen
		}
		if set.ContainsRange(pStart, pEnd) {
			buf[i/8] |= 1 << (7 - uint(i%8))
		}
	}
	return hex.EncodeToString(buf), pieceLen, numPieces
}

func ceilDivPositive(total, step int64) int64 {
	return (total-1)/step + 1
}
