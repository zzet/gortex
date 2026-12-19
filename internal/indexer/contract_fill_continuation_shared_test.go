package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func continuationProofFixture(t *testing.T) (*contractConvergence, *contractDeltaCache, []graph.ContractWork) {
	t.Helper()
	work := []graph.ContractWork{{Token: "captured", OriginGeneration: 7, RepoPrefix: "repo", FilePath: "repo/producer.go", InputVersion: "v", InputFingerprint: "f", State: graph.ContractWorkPending, Scope: graph.ContractWorkScope{LookupKeys: []string{"name:Value"}}}}
	stamp := ContractReceiptStamp{Fingerprint: "f", SourceFingerprint: "bytes", Accepted: true}
	producer := &contractUnit{path: "repo/producer.go", stamp: stamp, round: 1, declared: []string{"name:Value"}, rawDigest: "raw"}
	reader := &contractUnit{path: "repo/reader.go", stamp: stamp, round: 1, keys: map[string]bool{"name:Value": true}, rawDigest: "reader"}
	w := newContractWorkCoverage(work)
	w.anchored = true
	c := &contractConvergence{ctx: t.Context(), coverage: w, units: map[string]*contractUnit{producer.path: producer, reader.path: reader}, live: map[string]bool{producer.path: true, reader.path: true}, suspect: map[string]bool{}, repos: map[string]bool{"repo": true}, clock: contractChangeClock{clock: 1, last: map[string]ContractReceiptStamp{producer.path: stamp, reader.path: stamp}, lastCensus: map[string]bool{producer.path: true, reader.path: true}, changedAt: map[string]uint64{}}}
	w.observe(c)
	w.extracted(producer, producer.path)
	w.record(reader, []string{producer.path, reader.path})
	identity := contractDeltaIdentity{selection: "selected"}
	c.req.delta = &contractDeltaSession{identity: identity}
	p := &contractDeltaCache{identity: identity, units: cloneContractUnits(c.units), clock: cloneContractClock(c.clock)}
	p.continuation = checkpointContractFill(c, p, &contractProofStrings{})
	require.NotNil(t, p.continuation)
	require.Positive(t, p.continuation.metadataSize())
	for _, proof := range p.continuation.units {
		require.Same(t, p.units[proof.unit.path], proof.unit, "provenance aliases only its installed checkpoint unit")
	}
	c.units = p.units
	c.coverage = newContractWorkCoverage(work)
	c.coverage.anchored = true
	return c, p, work
}
