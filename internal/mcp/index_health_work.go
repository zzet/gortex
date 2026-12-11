package mcp

import (
	"strings"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
)

// indexHealthWorkOutstanding reports the store's durable work-outstanding
// records for the tracked repositories and the workspace. It reads the
// store's in-memory mirror, so it is stamped on every call outside the cached
// payload: a re-track that finishes must stop being reported at once, not
// after the cache ages out. Nil when nothing is outstanding.
func (s *Server) indexHealthWorkOutstanding() []daemon.WorkOutstandingStatus {
	if s.graph == nil {
		return nil
	}
	return daemon.WorkOutstandingFor(s.graph, s.workOutstandingScope())
}

// workOutstandingScope keeps the records of every loaded or configured
// repository, as daemon status does. A configured repository can be unloaded
// precisely because its automatic recovery stopped (the startup refuses its
// track past the bound); filtering on loaded indexers alone would hide the
// one record that says so. Nil, which keeps every record, when neither set is
// known.
func (s *Server) workOutstandingScope() func(string) bool {
	mi, cm := s.multiIndexer, s.configManager
	if mi == nil && cm == nil {
		return nil
	}
	configured := make(map[string]struct{})
	if cm != nil {
		for _, entry := range cm.Global().ReposSnapshot() {
			if prefix := strings.TrimPrefix(indexer.EffectiveRepoPrefix(cm, entry), "/"); prefix != "" {
				configured[prefix] = struct{}{}
			}
		}
	}
	return func(prefix string) bool {
		if _, ok := configured[prefix]; ok {
			return true
		}
		return mi != nil && mi.GetIndexer(prefix) != nil
	}
}
