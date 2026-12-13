package cache

import (
	"fmt"

	"github.com/sarchlab/akita/v5/mem"
)

// SetMapping selects the physical line address to directory set mapping.
type SetMapping string

const (
	SetMappingHash   SetMapping = "hash"
	SetMappingModulo SetMapping = "modulo"
	SetMappingXOR    SetMapping = "xor"
)

// SetIndexing selects how a cache directory maps physical addresses to sets.
type SetIndexing struct {
	// Mapping selects the algorithm. An omitted mapping uses hash.
	Mapping SetMapping `json:"mapping"`
	// LineStride is the distance, in global cache lines, between successive
	// slice-local lines for modulo indexing. Use 1 for a single cache or N
	// for a router striping individual lines across N slices. A stride that
	// disagrees with the routing can leave sets unreachable.
	LineStride uint64 `json:"line_stride"`
	// XORMasks selects bits of the global line number for each set bit.
	XORMasks []uint64 `json:"xor_masks"`
}

// IsZero reports whether the caller left all indexing options unspecified.
func (index SetIndexing) IsZero() bool {
	return index.Mapping == "" && index.LineStride == 0 && len(index.XORMasks) == 0
}

// Validate checks the parameters of the selected mapping.
func (index SetIndexing) Validate() error {
	if index.Mapping != SetMappingXOR && len(index.XORMasks) > 0 {
		return fmt.Errorf("only XOR set mapping uses XORMasks")
	}
	switch index.Mapping {
	case SetMappingXOR:
		if index.LineStride != 0 || len(index.XORMasks) == 0 {
			return fmt.Errorf("XOR set mapping requires XORMasks and no LineStride")
		}
		return mem.ValidateXORIndex(index.XORMasks, 1<<len(index.XORMasks), 1)
	case "", SetMappingHash:
		if index.LineStride != 0 {
			return fmt.Errorf("hash set mapping does not use LineStride")
		}
	case SetMappingModulo:
		if index.LineStride == 0 {
			return fmt.Errorf("modulo set mapping requires a positive LineStride")
		}
	default:
		return fmt.Errorf("unknown set mapping %q", index.Mapping)
	}
	return nil
}

// ValidateForGeometry checks the mapping, set count, and available line bits.
// Pass the block size in bytes.
func (index SetIndexing) ValidateForGeometry(numSets int, blockSize uint64) error {
	if err := index.Validate(); err != nil {
		return err
	}
	if index.Mapping == SetMappingXOR {
		return mem.ValidateXORIndex(index.XORMasks, numSets, blockSize)
	}
	return nil
}

// SetID returns the directory set for addr using a validated mapping.
func (index SetIndexing) SetID(addr uint64, blockSize, numSets int) int {
	switch index.Mapping {
	case "", SetMappingHash:
		return DirectorySetID(addr, blockSize, numSets)
	case SetMappingXOR:
		return int(mem.XORIndex(addr/uint64(blockSize), index.XORMasks))
	case SetMappingModulo:
		return int(addr / uint64(blockSize) / index.LineStride % uint64(numSets))
	default:
		panic(fmt.Sprintf("unknown set mapping %q", index.Mapping))
	}
}
