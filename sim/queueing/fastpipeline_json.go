package queueing

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/sarchlab/akita/v5/sim/timing"
)

// fastPipelineState is the JSON form of a FastPipeline: its geometry,
// frequency, and stall behavior, its synchronized cycle and pause, and its
// resident items in push order. The default stall behavior is left out, so a
// pipeline that does not set one encodes as it did before the setting existed.
// The clock is bound at runtime and the per-lane scratch is derived, so
// neither is saved.
type fastPipelineState[T any] struct {
	Width     int                    `json:"width"`
	NumStages int                    `json:"num_stages"`
	Freq      timing.Freq            `json:"freq"`
	Stall     PipelineStall          `json:"stall,omitempty"`
	Cycle     uint64                 `json:"cycle"`
	Paused    bool                   `json:"paused"`
	Entries   []fastPipelineEntry[T] `json:"entries"`
}

// MarshalJSON serializes the pipeline's geometry, timing, and resident items.
// It does not read the clock: items keep the position of the last
// synchronization and catch up once the restored pipeline has a clock.
func (p FastPipeline[T]) MarshalJSON() ([]byte, error) {
	return json.Marshal(fastPipelineState[T]{
		Width:     p.width,
		NumStages: p.numStages,
		Freq:      p.freq,
		Stall:     p.stall.name(),
		Cycle:     p.cycle,
		Paused:    p.paused,
		Entries:   p.entries,
	})
}

// UnmarshalJSON restores a pipeline from its JSON form and leaves its clock as
// it was. It reports an error for a push Pipeline snapshot, whose "stages" would
// otherwise be dropped, for a configured pipeline whose frequency has no nonzero
// picosecond period, for an unknown stall behavior, and for entries that do not
// fit the saved geometry or stall behavior. On error p is unchanged.
func (p *FastPipeline[T]) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if _, legacy := fields["stages"]; legacy {
		return errors.New("fast pipeline: cannot restore a push Pipeline snapshot; " +
			"its in-flight items are not migrated")
	}

	var s fastPipelineState[T]
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s.NumStages > 0 && !hasPicosecondPeriod(s.Freq) {
		return fmt.Errorf("fast pipeline: snapshot frequency %d has no nonzero picosecond period", s.Freq)
	}
	mode, err := s.Stall.mode()
	if err != nil {
		return fmt.Errorf("fast pipeline: %w", err)
	}

	counts := make(map[int]int, min(len(s.Entries), max(s.Width, 0)))
	for _, e := range s.Entries {
		if e.Lane < 0 || e.Lane >= s.Width || e.Progress < 0 || e.Progress > s.NumStages {
			return fmt.Errorf("fast pipeline: entry at lane %d with progress %d "+
				"does not fit %d lanes and %d stages",
				e.Lane, e.Progress, s.Width, s.NumStages)
		}
		counts[e.Lane]++
		if counts[e.Lane] > s.NumStages {
			return fmt.Errorf("fast pipeline: lane %d holds more than %d items",
				e.Lane, s.NumStages)
		}
	}

	if mode == stallGlobal {
		if err := validateRigidEntries(s.Entries, s.NumStages); err != nil {
			return err
		}
	}

	p.width = s.Width
	p.numStages = s.NumStages
	p.freq = s.Freq
	p.stall = mode
	p.cycle = s.Cycle
	p.paused = s.Paused
	p.entries = s.Entries
	p.storage = s.Entries
	p.lanes = p.restoredLanes()
	p.laneScratch = nil

	return nil
}

func (p *FastPipeline[T]) restoredLanes() []laneAdmission {
	if len(p.entries) == 0 {
		return nil
	}
	lanes := make([]laneAdmission, p.width)
	for i := range p.entries {
		e := &p.entries[i]
		lane := &lanes[e.Lane]
		lane.count++
		lane.pushed = lane.pushed || e.Progress == 0
	}
	return lanes
}

// validateRigidEntries checks what only a rigid pipeline guarantees. Its items
// move together, so none is ahead of an older one, and the items with equal
// progress were pushed in one cycle, into different lanes. A ready item stalls
// the pipeline before the next push, so a pipeline whose oldest item is ready
// holds no item that was just pushed.
func validateRigidEntries[T any](entries []fastPipelineEntry[T], numStages int) error {
	var row []int

	for i, e := range entries {
		if i > 0 && e.Progress > entries[i-1].Progress {
			return fmt.Errorf("fast pipeline: entry %d of a %s pipeline is ahead of an older entry",
				i, PipelineStallGlobal)
		}

		if i > 0 && e.Progress != entries[i-1].Progress {
			row = row[:0]
		}
		if slices.Contains(row, e.Lane) {
			return fmt.Errorf("fast pipeline: lane %d of a %s pipeline holds two items with progress %d",
				e.Lane, PipelineStallGlobal, e.Progress)
		}
		row = append(row, e.Lane)

		if e.Progress == 0 && entries[0].Progress == numStages {
			return fmt.Errorf("fast pipeline: entry %d of a stalled %s pipeline has no progress",
				i, PipelineStallGlobal)
		}
	}

	return nil
}
