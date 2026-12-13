package inspect_test

import (
	"testing"

	"github.com/sarchlab/akita/v5/inspect"
	"github.com/sarchlab/akita/v5/inspect/schema"
	"github.com/stretchr/testify/require"
)

func TestMemoryConfigurationSchema(t *testing.T) {
	definitions, errs := inspect.Inspect(inspect.Options{Dir: ".."},
		"./mem/dram", "./mem/cache/writethrough", "./mem/simplebankedmemory", "./mem/vm/tlb")
	require.Empty(t, errs)
	require.Len(t, definitions, 4)
	fields := map[string]map[string]schema.Field{}
	for _, definition := range definitions {
		fields[definition.Name] = map[string]schema.Field{}
		for _, field := range definition.Spec {
			fields[definition.Name][field.Name] = field
		}
		for _, port := range definition.Ports {
			if definition.Name == "tlb" && port.Name == "Top" {
				require.Equal(t, "github.com/sarchlab/akita/v5/mem/vm/addrtransprotocol", port.Roles[0].Protocol)
			}
		}
	}
	protocol := fields["dram"]["Protocol"]
	require.Equal(t, "ddr3", protocol.Default)
	require.Contains(t, protocol.Choices, "ddr4")
	require.Contains(t, protocol.Choices, "hbm3e")
	require.ElementsMatch(t, []string{"close", "open"}, fields["dram"]["PagePolicy"].Choices)
	require.ElementsMatch(t, []string{"write-around", "write-evict", "write-through"},
		fields["writethrough"]["WritePolicy"].Choices)
	conversion := fields["simplebankedmemory"]["BankAddressConversion"]
	require.Equal(t, "bank_address_conversion", conversion.JSONName)
	require.Len(t, conversion.Fields, 5)
	require.Equal(t, "kind", conversion.Fields[0].JSONName)
	require.Equal(t, []string{"interleaving"}, conversion.Fields[0].Choices)
	t.Log("inspector exposes DRAM/write-policy choices, five flat conversion fields, and addrtransprotocol roles")
}

func TestCacheArbitrationSchema(t *testing.T) {
	definitions, errs := inspect.Inspect(inspect.Options{Dir: ".."},
		"./mem/cache/writethrough", "./mem/cache/writeback")
	require.Empty(t, errs)
	require.Len(t, definitions, 2)

	for _, definition := range definitions {
		fields := map[string]schema.Field{}
		for _, field := range definition.Spec {
			fields[field.Name] = field
		}

		index := fields["SetIndexing"]
		require.Equal(t, "set_indexing", index.JSONName)
		require.Len(t, index.Fields, 2)
		require.Contains(t, index.Default, "Mapping")
		require.Equal(t, "hash", index.Default.(map[string]any)["Mapping"])
		require.Equal(t, "mapping", index.Fields[0].JSONName)
		require.ElementsMatch(t, []string{"hash", "modulo", "xor"}, index.Fields[0].Choices)
		require.Equal(t, "line_stride", index.Fields[1].JSONName)
		require.Equal(t, "set_xor_masks", fields["SetXORMasks"].JSONName)
		require.Equal(t, "xor_masks", fields["Bottom"].Fields[2].JSONName)

		banks := fields["TagBanks"]
		require.Equal(t, "tag_banks", banks.JSONName, definition.Name)
		require.Len(t, banks.Fields, 5, definition.Name)
		require.Equal(t, "mapping", banks.Fields[2].JSONName, definition.Name)
		require.ElementsMatch(t, []string{"modulo", "bits"}, banks.Fields[2].Choices, definition.Name)

		for name, jsonName := range map[string]string{
			"DirAdmitWindow":         "dir_admit_window",
			"DirIssueWindow":         "dir_issue_window",
			"BankAdmitWindow":        "bank_admit_window",
			"BankIssueWindow":        "bank_issue_window",
			"DirAdmitQueueCapacity":  "dir_admit_queue_capacity",
			"DirIssueQueueCapacity":  "dir_issue_queue_capacity",
			"BankAdmitQueueCapacity": "bank_admit_queue_capacity",
			"BankIssueQueueCapacity": "bank_issue_queue_capacity",
		} {
			field := fields[name]
			require.Equal(t, jsonName, field.JSONName, "%s.%s", definition.Name, name)
			require.EqualValues(t, 0, field.Default, "%s.%s defaults to today's behavior", definition.Name, name)
			require.NotEmpty(t, field.Doc, "%s.%s", definition.Name, name)
		}

		for name, jsonName := range map[string]string{
			"DirPipelineStall":  "dir_pipeline_stall",
			"BankPipelineStall": "bank_pipeline_stall",
		} {
			field := fields[name]
			require.Equal(t, jsonName, field.JSONName, "%s.%s", definition.Name, name)
			require.ElementsMatch(t,
				[]string{"lane-independent", "last-stage-blocking", "global-stall"}, field.Choices,
				"%s.%s", definition.Name, name)
			require.Equal(t, "", field.Default, "%s.%s defaults to lane-independent", definition.Name, name)
			require.NotEmpty(t, field.Doc, "%s.%s", definition.Name, name)
		}
	}

	t.Log("both caches default to hash set indexing and zero-valued arbitration settings")
}

func TestMMUCachePeerAddressesInSpec(t *testing.T) {
	definitions, errs := inspect.Inspect(inspect.Options{Dir: ".."}, "./mem/vm/mmuCache")
	require.Empty(t, errs)
	require.Len(t, definitions, 1)
	definition := definitions[0]
	require.Empty(t, definition.Resources)
	fields := map[string]schema.Field{}
	for _, field := range definition.Spec {
		fields[field.Name] = field
	}
	require.Equal(t, "low_module", fields["LowModule"].JSONName)
	require.Equal(t, "up_module", fields["UpModule"].JSONName)
	require.NotContains(t, fields, "LowModulePort")
	require.NotContains(t, fields, "UpModulePort")
	t.Log("inspector exposes low_module and up_module in Spec with no Resources fields")
}

func TestPageTableMMUSchema(t *testing.T) {
	definitions, errs := inspect.Inspect(inspect.Options{Dir: ".."}, "./mem/vm/pagetablemmu")
	require.Empty(t, errs)
	require.Len(t, definitions, 1)
	d := definitions[0]
	require.Empty(t, d.Resources)
	fields := map[string]schema.Field{}
	for _, f := range d.Spec {
		fields[f.Name] = f
	}
	require.Len(t, fields["Banks"].Default, 3)
	require.Len(t, fields["Banks"].Fields, 2)
	require.Equal(t, "fault_handler", fields["FaultHandler"].JSONName)
	require.Equal(t, "memory", fields["Memory"].JSONName)
	width := fields["MaxZeroWriteSize"]
	require.Equal(t, "max_zero_write_size", width.JSONName)
	require.EqualValues(t, 64, width.Default)
	require.Equal(t, float64(0), *width.Min)
	require.Equal(t, float64(64), *width.Max)
	require.Contains(t, width.Doc, "8, 16, 32 or 64")
	roles := map[string]string{}
	for _, p := range d.Ports {
		require.Len(t, p.Roles, 1)
		roles[p.Name] = p.Roles[0].Protocol + "." + p.Roles[0].Role
	}
	const m = "github.com/sarchlab/akita/v5/mem/"
	require.Equal(t, map[string]string{
		"Top":       m + "vm/addrtransprotocol.responder",
		"PageFault": m + "vm/pagefaultprotocol.requester",
		"FaultIn":   m + "vm/pagefaultprotocol.responder",
		"Memory":    m + "memprotocol.requester",
		"Control":   m + "vm/pagetableprotocol.responder",
	}, roles)
}
