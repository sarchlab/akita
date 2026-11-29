package cache

import (
	"testing"

	"github.com/sarchlab/akita/v5/mem/vm"
	"github.com/stretchr/testify/require"
)

func vmPID(pid uint32) vm.PID { return vm.PID(pid) }

func TestTagBanksZeroValueIsDisabled(t *testing.T) {
	var banks TagBanks

	require.NoError(t, banks.Validate())
	require.False(t, banks.Enabled())

	var ports TagPortState
	for range 100 {
		require.True(t, ports.Acquire(banks, 0, 0))
	}
	require.Empty(t, ports.Used, "a disabled model keeps no usage")
}

func TestTagBanksModuloMapping(t *testing.T) {
	banks := TagBanks{NumBanks: 4, PortsPerBank: 1}
	require.NoError(t, banks.Validate())
	for line := range uint64(16) {
		require.Equal(t, int(line%4), banks.BankOfLine(line))
	}

	banks = TagBanks{NumBanks: 3, PortsPerBank: 1, Mapping: TagBankMappingModulo, Shift: 2}
	require.NoError(t, banks.Validate())
	for line := range uint64(32) {
		require.Equal(t, int(line>>2%3), banks.BankOfLine(line))
	}
}

func TestTagBanksBitsMapping(t *testing.T) {
	banks := TagBanks{NumBanks: 4, PortsPerBank: 2, Mapping: TagBankMappingBits, Bits: []int{5, 1}}
	require.NoError(t, banks.Validate())

	require.Equal(t, 0, banks.BankOfLine(0b000000))
	require.Equal(t, 1, banks.BankOfLine(0b100000), "bit 5 is the low index bit")
	require.Equal(t, 2, banks.BankOfLine(0b000010), "bit 1 is the high index bit")
	require.Equal(t, 3, banks.BankOfLine(0b100010))
	require.Equal(t, 3, banks.BankOfLine(0b111111), "other bits do not matter")
}

func TestTagBanksRejectInconsistentSettings(t *testing.T) {
	for name, banks := range map[string]TagBanks{
		"negative banks":            {NumBanks: -1},
		"ports without banks":       {PortsPerBank: 1},
		"mapping without banks":     {Mapping: TagBankMappingModulo},
		"shift without banks":       {Shift: 1},
		"bits without banks":        {Bits: []int{0}},
		"no ports":                  {NumBanks: 2},
		"negative ports":            {NumBanks: 2, PortsPerBank: -1},
		"unknown mapping":           {NumBanks: 2, PortsPerBank: 1, Mapping: "hash"},
		"negative shift":            {NumBanks: 2, PortsPerBank: 1, Shift: -1},
		"shift past the line bits":  {NumBanks: 2, PortsPerBank: 1, Shift: 64},
		"modulo with bits":          {NumBanks: 2, PortsPerBank: 1, Bits: []int{0}},
		"bits with shift":           {NumBanks: 2, PortsPerBank: 1, Mapping: TagBankMappingBits, Shift: 1, Bits: []int{0}},
		"too few bits":              {NumBanks: 4, PortsPerBank: 1, Mapping: TagBankMappingBits, Bits: []int{0}},
		"banks not a power of two":  {NumBanks: 3, PortsPerBank: 1, Mapping: TagBankMappingBits, Bits: []int{0, 1}},
		"repeated bit":              {NumBanks: 4, PortsPerBank: 1, Mapping: TagBankMappingBits, Bits: []int{3, 3}},
		"negative bit":              {NumBanks: 2, PortsPerBank: 1, Mapping: TagBankMappingBits, Bits: []int{-1}},
		"bit past the line bits":    {NumBanks: 2, PortsPerBank: 1, Mapping: TagBankMappingBits, Bits: []int{64}},
		"bits mapping without bits": {NumBanks: 2, PortsPerBank: 1, Mapping: TagBankMappingBits},
	} {
		require.Error(t, banks.Validate(), name)
	}

	oneBank := TagBanks{NumBanks: 1, PortsPerBank: 2}
	require.NoError(t, oneBank.Validate(), "one bank is a shared lookup-port limit")
	require.True(t, oneBank.Enabled())
}

func TestTagPortsAreSharedPerBankAndRefreshEachCycle(t *testing.T) {
	banks := TagBanks{NumBanks: 2, PortsPerBank: 2}
	var ports TagPortState

	require.True(t, ports.Acquire(banks, 5, 0))
	require.True(t, ports.Acquire(banks, 5, 2))
	require.False(t, ports.Acquire(banks, 5, 4), "bank 0 has served its two lookups")
	require.False(t, ports.Acquire(banks, 5, 0), "a failed request takes no port")
	require.True(t, ports.Acquire(banks, 5, 1), "bank 1 is independent")
	require.Equal(t, []int{2, 1}, ports.Used)

	require.True(t, ports.Acquire(banks, 6, 4), "ports refresh in the next cycle")
	require.Equal(t, TagPortState{Cycle: 6, Used: []int{1, 0}}, ports)
}
