package indexer

func (p *schedulerProbe) unitOf(actor ContractActor) contractAdmissionUnit {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	return p.c.actors[actor].unit()
}
