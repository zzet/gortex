package indexer

import "sync"

// trigramDirtySet holds the repo-relative paths index passes have changed
// since the text index last read them, so that a search patches those files
// instead of rebuilding from the whole corpus.
//
// It has its own lock: a save notes its paths here, and must not wait out a
// patch or a build, which hold trigramMu while they read files. A search takes
// this lock under trigramMu, never the other way round.
type trigramDirtySet struct {
	mu        sync.Mutex
	recording bool
	paths     map[string]struct{}
}

// record starts over with an empty set. A build calls it before it reads its
// first file: a change noted from then on may have come after that read.
func (s *trigramDirtySet) record() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recording = true
	s.paths = nil
}

// stop drops the set. Without a text index there is nothing to patch.
func (s *trigramDirtySet) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recording = false
	s.paths = nil
}

// note adds paths, and reports false when no text index is live or being built.
func (s *trigramDirtySet) note(paths []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.recording {
		return false
	}
	if s.paths == nil {
		s.paths = make(map[string]struct{}, len(paths))
	}
	for _, p := range paths {
		if p != "" {
			s.paths[p] = struct{}{}
		}
	}
	return true
}

// take hands over the set if it has at most limit paths. The caller must read
// the files only afterwards: a path noted again meanwhile lands in the new set
// and is read once more.
func (s *trigramDirtySet) take(limit int) map[string]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.paths) > limit {
		return nil
	}
	taken := s.paths
	s.paths = nil
	return taken
}

// putBack returns what the caller of take did not get to read.
func (s *trigramDirtySet) putBack(paths map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paths == nil {
		s.paths = paths
		return
	}
	for p := range paths {
		s.paths[p] = struct{}{}
	}
}

func (s *trigramDirtySet) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.paths)
}
