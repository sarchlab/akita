package mem

import (
	"fmt"
	"math/bits"
)

// XORIndex builds a zero-based index. Bit i is the parity of the bits
// selected by masks[i] in the absolute stripe or cache-line number.
// ValidateXORIndex checks the mapping before the first lookup.
func XORIndex(line uint64, masks []uint64) uint64 {
	var index uint64
	for i, mask := range masks {
		index |= uint64(bits.OnesCount64(line&mask)&1) << i
	}
	return index
}

// ValidateXORIndex requires one independent mask per output bit. This
// does not guarantee coverage after a different mapper filters the
// address stream. Check the composed mapping at system configuration.
func ValidateXORIndex(masks []uint64, count int, unit uint64) error {
	if count < 2 || count&(count-1) != 0 || len(masks) != bits.Len(uint(count))-1 {
		return fmt.Errorf("XOR indexing requires a power of two above one and one mask per index bit")
	}
	if unit == 0 || unit&(unit-1) != 0 {
		return fmt.Errorf("XOR indexing requires a power-of-two unit size")
	}
	// Gaussian elimination over GF(2). The leading bit of each basis
	// vector identifies its pivot. A zero remainder means dependence.
	var basis [64]uint64
	for i, row := range masks {
		if row > ^uint64(0)/unit {
			return fmt.Errorf("XOR mask %d exceeds the addressable line range", i)
		}
		for row != 0 {
			bit := bits.TrailingZeros64(row)
			if basis[bit] == 0 {
				basis[bit] = row
				break
			}
			row ^= basis[bit]
		}
		if row == 0 {
			return fmt.Errorf("XOR mask %d is zero or dependent on previous masks", i)
		}
	}
	return nil
}
