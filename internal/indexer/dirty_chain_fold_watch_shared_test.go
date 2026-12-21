package indexer

import "context"

type refusingFold struct {
	chainFoldSteps
	err error
}

func (f refusingFold) Step(context.Context) (bool, error) { return false, f.err }
