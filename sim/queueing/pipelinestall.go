package queueing

import "fmt"

// PipelineStall selects what a FastPipeline does when its consumer leaves a
// ready item in place.
type PipelineStall string

const (
	// PipelineStallLaneIndependent lets every lane work on its own: a ready
	// head leaves whenever the consumer takes it, and the items behind a head
	// that stays move up to it. An item in one lane can therefore leave
	// before an older item in another lane. It is also the behavior of an
	// empty PipelineStall.
	PipelineStallLaneIndependent PipelineStall = "lane-independent"

	// PipelineStallLastStageBlocking moves items inside their lanes as
	// PipelineStallLaneIndependent does, but lets them leave only in the
	// order they were pushed: a ready head waits in its last stage for every
	// older item in the pipeline to leave first.
	PipelineStallLastStageBlocking PipelineStall = "last-stage-blocking"

	// PipelineStallGlobal makes the pipeline rigid: all items move together.
	// A cycle that ends with a ready item still in the pipeline stalls it. A
	// stalled pipeline moves no item and accepts no new item, and it resumes
	// once every ready item has left. Items leave in the order they were
	// pushed.
	PipelineStallGlobal PipelineStall = "global-stall"
)

// Validate reports whether s names a stall behavior.
func (s PipelineStall) Validate() error {
	_, err := s.mode()

	return err
}

// stallMode is the compact form of a PipelineStall that the pipeline branches
// on.
type stallMode uint8

const (
	stallLaneIndependent stallMode = iota
	stallLastStageBlocking
	stallGlobal
)

func (s PipelineStall) mode() (stallMode, error) {
	switch s {
	case "", PipelineStallLaneIndependent:
		return stallLaneIndependent, nil
	case PipelineStallLastStageBlocking:
		return stallLastStageBlocking, nil
	case PipelineStallGlobal:
		return stallGlobal, nil
	default:
		return stallLaneIndependent, fmt.Errorf("unsupported pipeline stall %q", string(s))
	}
}

// name returns the PipelineStall of a mode. The default mode has the empty
// name, so that a pipeline without a stall setting encodes as it always has.
func (m stallMode) name() PipelineStall {
	switch m {
	case stallLastStageBlocking:
		return PipelineStallLastStageBlocking
	case stallGlobal:
		return PipelineStallGlobal
	default:
		return ""
	}
}
