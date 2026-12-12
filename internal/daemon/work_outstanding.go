package daemon

import "github.com/zzet/gortex/internal/graph"

// WorkOutstandingStatus is one durable work-outstanding record: a repository
// whose re-track or first index was cut short, whose deferred passes have not
// run, or (with an empty Prefix) the workspace passes a startup still owes.
// While a record is present the repository's graph is not what its freshness
// row claims.
type WorkOutstandingStatus struct {
	Prefix string `json:"prefix"`
	Kind   string `json:"kind"`
	Phase  string `json:"phase,omitempty"`
	// Passes are the deferred passes still owed, or for the workspace record
	// the repository prefixes its passes still have to cover.
	Passes      []string `json:"passes,omitempty"`
	Attempts    int      `json:"attempts,omitempty"`
	StartedUnix int64    `json:"started_unix,omitempty"`
	// RecoveryStopped: automatic recovery gave up after the attempt bound;
	// Summary names the action that recovers it.
	RecoveryStopped bool   `json:"recovery_stopped,omitempty"`
	Summary         string `json:"summary"`
}

// WorkOutstandingFor lists the store's work-outstanding records for the
// tracked repositories, plus the workspace record. It reads only the store's
// in-memory mirror, never SQL, so status and health polling can call it on
// every request. tracked filters out a prefix the daemon no longer tracks (its
// record is the orphan sweep's to remove); nil keeps every prefix. A store
// without the capability reports nothing.
func WorkOutstandingFor(store graph.Store, tracked func(prefix string) bool) []WorkOutstandingStatus {
	ws, ok := store.(graph.RepoWorkStore)
	if !ok || ws == nil {
		return nil
	}
	return WorkOutstandingFromRows(ws.AllRepoWork(), tracked)
}

// WorkOutstandingFromRows converts records already read, for the read-only
// CLI path that opens the store file instead of a live handle.
func WorkOutstandingFromRows(rows []graph.RepoWork, tracked func(prefix string) bool) []WorkOutstandingStatus {
	var out []WorkOutstandingStatus
	for _, row := range rows {
		if row.RepoPrefix != "" && tracked != nil && !tracked(row.RepoPrefix) {
			continue
		}
		out = append(out, WorkOutstandingStatus{
			Prefix:          row.RepoPrefix,
			Kind:            string(row.Kind),
			Phase:           row.Phase,
			Passes:          append([]string(nil), row.Passes...),
			Attempts:        row.Attempts,
			StartedUnix:     row.StartedAt,
			RecoveryStopped: row.RecoveryExhausted(),
			Summary:         row.Summary(),
		})
	}
	return out
}
