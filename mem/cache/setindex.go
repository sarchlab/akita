package cache

import "fmt"

// SetMapping selects the physical line address to directory set mapping.
type SetMapping string

const (
	SetMappingHash   SetMapping = "hash"
	SetMappingModulo SetMapping = "modulo"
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
	switch index.Mapping {
	case "", SetMappingHash:
		return DirectorySetID(addr, blockSize, numSets)
	case SetMappingModulo:
		return int(addr / uint64(blockSize) / index.LineStride % uint64(numSets))
	default:
		panic(fmt.Sprintf("unknown set mapping %q", index.Mapping))
	}
}
