package indexer

import "context"

type contractCoreBackendProbe struct {
	prior                             *contractBoundaryReceipt
	known                             bool
	priorErr, beginErr, dependentsErr error
	dependents                        []contractCoreDependent
	begun                             [][]contractCoreInputChange
	accepted                          int
	receipts                          map[string]*contractBoundaryReceipt
	pendingReceipts                   map[string]*contractBoundaryReceipt
	onAccept                          func()
}

func (p *contractCoreBackendProbe) PriorBoundaryReceipt(_ context.Context, path string) (*contractBoundaryReceipt, bool, error) {
	if p.receipts != nil {
		return p.receipts[path], p.known, p.priorErr
	}
	return p.prior, p.known, p.priorErr
}
func (p *contractCoreBackendProbe) BoundaryDependents(context.Context, []string) ([]contractCoreDependent, error) {
	return p.dependents, p.dependentsErr
}
func (p *contractCoreBackendProbe) BeginBoundaryMutation(_ context.Context, changes []contractCoreInputChange) error {
	if p.beginErr != nil {
		return p.beginErr
	}
	p.begun = append(p.begun, changes)
	if p.pendingReceipts != nil {
		for _, change := range changes {
			p.pendingReceipts[change.FilePath] = change.Current
		}
	}
	return nil
}
func (p *contractCoreBackendProbe) AcceptBoundaryMutation(context.Context) error {
	p.accepted++
	if p.receipts != nil {
		for path, receipt := range p.pendingReceipts {
			p.receipts[path] = receipt
		}
	}
	if p.onAccept != nil {
		p.onAccept()
	}
	return nil
}
