package cache

import (
	"fmt"
	"slices"
)

// TagBankMapping selects how a cache-line number maps to a tag bank.
type TagBankMapping string

const (
	// TagBankMappingModulo maps line number n to bank (n >> Shift) % NumBanks.
	// It is also the mapping of an empty TagBankMapping.
	TagBankMappingModulo TagBankMapping = "modulo"

	// TagBankMappingBits forms the bank index from the line-number bits listed
	// in Bits, least significant index bit first.
	TagBankMappingBits TagBankMapping = "bits"
)

// lineNumberBits is the width of a cache-line number.
const lineNumberBits = 64

// TagBanks configures the tag banks of a cache directory. A directory lookup
// needs a lookup port of the bank that holds its line's tag, and every bank
// serves PortsPerBank lookups per cycle. The zero value disables the model:
// lookups are then limited only by the directory width.
//
// The bank depends only on the cache-line number (address >> Log2BlockSize),
// so every access to a line uses the same bank.
type TagBanks struct {
	// NumBanks is the number of tag banks. Zero disables tag-bank contention.
	NumBanks int `json:"num_banks"`

	// PortsPerBank is the number of lookups a bank serves per cycle.
	PortsPerBank int `json:"ports_per_bank"`

	// Mapping selects the line-to-bank mapping; empty means "modulo".
	Mapping TagBankMapping `json:"mapping"`

	// Shift drops low line-number bits before the modulo mapping.
	Shift int `json:"shift"`

	// Bits lists the line-number bit positions of the bits mapping. It needs
	// log2(NumBanks) distinct positions.
	Bits []int `json:"bits"`
}

// Enabled reports whether tag-bank contention is modeled.
func (t TagBanks) Enabled() bool {
	return t.NumBanks > 0
}

// Validate reports whether the configuration is consistent.
func (t TagBanks) Validate() error {
	if t.NumBanks < 0 {
		return fmt.Errorf("tag banks: NumBanks must not be negative")
	}

	if !t.Enabled() {
		if t.PortsPerBank != 0 || t.Mapping != "" || t.Shift != 0 || len(t.Bits) != 0 {
			return fmt.Errorf("tag banks: settings need a positive NumBanks")
		}

		return nil
	}

	if t.PortsPerBank <= 0 {
		return fmt.Errorf("tag banks: PortsPerBank must be positive")
	}

	switch t.Mapping {
	case "", TagBankMappingModulo:
		if t.Shift < 0 || t.Shift >= lineNumberBits || len(t.Bits) != 0 {
			return fmt.Errorf("tag banks: modulo mapping needs a Shift in [0, %d) and no Bits",
				lineNumberBits)
		}

		return nil
	case TagBankMappingBits:
		return t.validateBits()
	default:
		return fmt.Errorf("tag banks: unsupported mapping %q", t.Mapping)
	}
}

func (t TagBanks) validateBits() error {
	if t.Shift != 0 {
		return fmt.Errorf("tag banks: bits mapping does not use Shift")
	}

	if len(t.Bits) >= lineNumberBits || t.NumBanks != 1<<len(t.Bits) {
		return fmt.Errorf("tag banks: bits mapping needs log2(NumBanks) Bits, got %d for %d banks",
			len(t.Bits), t.NumBanks)
	}

	for i, bit := range t.Bits {
		if bit < 0 || bit >= lineNumberBits || slices.Contains(t.Bits[:i], bit) {
			return fmt.Errorf("tag banks: Bits must be distinct positions in [0, %d)",
				lineNumberBits)
		}
	}

	return nil
}

// BankOfLine returns the tag bank of the cache line with the given line
// number, which is the line's address divided by the block size. The
// configuration must be enabled and valid.
func (t TagBanks) BankOfLine(line uint64) int {
	if t.Mapping == TagBankMappingBits {
		bank := 0
		for i, bit := range t.Bits {
			bank |= int(line>>uint(bit)&1) << i
		}

		return bank
	}

	return int((line >> uint(t.Shift)) % uint64(t.NumBanks))
}

// TagPortState counts the lookups each tag bank has served in one cycle.
type TagPortState struct {
	Cycle uint64 `json:"cycle"`
	Used  []int  `json:"used"`
}

// Acquire takes a lookup port for the cache line with the given line number
// in the given cycle, and reports whether the line's bank had one free. It
// always succeeds while tag banks are disabled.
func (s *TagPortState) Acquire(banks TagBanks, cycle, line uint64) bool {
	if !banks.Enabled() {
		return true
	}

	if len(s.Used) != banks.NumBanks {
		s.Used = make([]int, banks.NumBanks)
		s.Cycle = cycle
	}

	if s.Cycle != cycle {
		clear(s.Used)
		s.Cycle = cycle
	}

	bank := banks.BankOfLine(line)
	if s.Used[bank] >= banks.PortsPerBank {
		return false
	}

	s.Used[bank]++

	return true
}
