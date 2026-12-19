package indexer

// A method that both reads and writes a field keeps one direct capability row
// for it, and the whole index keeps the read. The per-save pass decides
// whether a method's mutated-field set changed (and so whether its receiver
// callers need re-deriving) from the writes, and it re-derives rows in the
// whole index's representative order; both must agree with the whole index,
// or every save of such a file re-derives — and republishes — every
// transitive receiver caller.
func capabilityWriteSetTree() map[string]string {
	return map[string]string{
		"pkg/state.go": `package pkg

import "sync"

type Store struct {
	mu sync.Mutex
	n  int
}

func (s *Store) Bump() int {
	if s.n > 10 {
		return s.n
	}
	s.n = s.n + 1
	return 0
}

func (s *Store) Reset() int {
	s.n = 0
	return s.n
}

func (s *Store) Other() int { return 1 }
`,
		"pkg/use.go": `package pkg

func (s *Store) Touch() { s.Bump() }

func (s *Store) Outer() {
	s.Touch()
}

func (s *Store) Far() {
	s.Outer()
}

func (s *Store) Both() { s.Reset(); s.Bump() }
`,
	}
}
