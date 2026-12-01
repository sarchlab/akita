package batchrob

import (
	"github.com/sarchlab/akita/v5/sim/timing"
)

// DefaultSpec returns the component's default configuration.
func DefaultSpec() Spec {
	return Spec{
		Freq:           1 * timing.GHz,
		BufferSize:     128,
		NumReqPerCycle: 4,
	}
}

func (m *middlewares) Initialize(c *Comp) {
	if c.Spec.NumReqPerCycle <= 0 || c.Spec.BufferSize <= 0 {
		panic("batchrob: NumReqPerCycle and BufferSize must be positive")
	}
	*m = middlewares{Pipeline: &middleware{comp: c}}
}
