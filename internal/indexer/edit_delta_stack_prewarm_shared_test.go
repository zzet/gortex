package indexer

import "context"

// openFixed opens the same base for every unit of pre-warm work.
func openFixed(base LayerBase) func(context.Context) (LayerBase, func(), error) {
	return func(context.Context) (LayerBase, func(), error) { return base, func() {}, nil }
}
