package mcp

import "github.com/zzet/gortex/internal/daemon"

// indexHealthWorkOutstanding reports the store's durable work-outstanding
// records for the tracked repositories and the workspace. It reads the
// store's in-memory mirror, so it is stamped on every call outside the cached
// payload: a re-track that finishes must stop being reported at once, not
// after the cache ages out. Nil when nothing is outstanding.
func (s *Server) indexHealthWorkOutstanding() []daemon.WorkOutstandingStatus {
	if s.graph == nil {
		return nil
	}
	var tracked func(string) bool
	if s.multiIndexer != nil {
		mi := s.multiIndexer
		tracked = func(prefix string) bool { return mi.GetIndexer(prefix) != nil }
	}
	return daemon.WorkOutstandingFor(s.graph, tracked)
}
