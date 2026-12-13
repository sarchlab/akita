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
}

// Validate checks the parameters of the selected mapping.
func (index SetIndexing) Validate() error {
	switch index.Mapping {
	case SetMappingXOR:
		return fmt.Errorf("XOR set mapping requires SetXORMasks")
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

// SetID returns the directory set for addr using a validated mapping.
func (index SetIndexing) SetID(addr uint64, blockSize, numSets int) int {
	return index.WithXORMasks(nil).SetID(addr, blockSize, numSets)
}

// SetSelector binds the comparable SetIndexing value to the optional XOR
// masks in a cache Spec. It borrows the immutable masks without copying them.
type SetSelector struct {
	index SetIndexing
	masks []uint64
}

// WithXORMasks binds the directory mapping to its Spec's SetXORMasks.
// Hash and modulo mappings require an empty slice.
func (index SetIndexing) WithXORMasks(masks []uint64) SetSelector {
	return SetSelector{index: index, masks: masks}
}

// ValidateForGeometry checks the mapping against a set count and block size in bytes.
func (s SetSelector) ValidateForGeometry(numSets int, blockSize uint64) error {
	if s.index.Mapping == SetMappingXOR {
		if s.index.LineStride != 0 || len(s.masks) == 0 {
			return fmt.Errorf("XOR set mapping requires SetXORMasks and no LineStride")
		}
		return mem.ValidateXORIndex(s.masks, numSets, blockSize)
	}
	if len(s.masks) != 0 {
		return fmt.Errorf("only XOR set mapping uses SetXORMasks")
	}
	return s.index.Validate()
}

// SetID returns the directory set for addr using a validated selector.
func (s SetSelector) SetID(addr uint64, blockSize, numSets int) int {
	switch s.index.Mapping {
	case "", SetMappingHash:
		return DirectorySetID(addr, blockSize, numSets)
	case SetMappingXOR:
		if len(s.masks) == 0 {
			panic("XOR set mapping requires SetXORMasks")
		}
		return int(mem.XORIndex(addr/uint64(blockSize), s.masks))
	case SetMappingModulo:
		return int(addr / uint64(blockSize) / s.index.LineStride % uint64(numSets))
	default:
		panic(fmt.Sprintf("unknown set mapping %q", s.index.Mapping))
	}
}
