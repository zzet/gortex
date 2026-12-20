package mcp

import "time"

// freshCallersFixtureReadBudget widens the projection allowance of a fresh
// callers request whose owner transition (a real reindex, retirement or peer
// commit) runs inside that allowance. Production keeps projectedReadBudget;
// on a loaded host the transition alone can outlast it, which made these
// tests measure the host instead of the binding. The caller and freshness
// deadlines still cap the widened allowance.
const freshCallersFixtureReadBudget = 2 * time.Second
