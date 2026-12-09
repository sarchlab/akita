// Package writethrough provides a unified GPU cache implementation supporting
// multiple write policies (write-around, write-evict, write-through) via the
// Spec.WritePolicy field. Spec.SourceWritePolicies gives the writes of single
// requesters a policy of their own.
//
// The cache is a ticking component. The system builder builds it with
// modeling.MakeBuilder[*Comp](DefaultSpec()): configuration is supplied as a whole through WithSpec
// (start from DefaultSpec()), the engine and registration come from
// WithSimulation, the required shared storage is supplied through WithResources,
// and routing is configured by Spec.Bottom.
// and the Top, Bottom, and Control port instances, created with
// twowaybuffered.MakeBuilder so the caller chooses the buffer sizes, are passed with
// BindPort after construction.
package writethrough
