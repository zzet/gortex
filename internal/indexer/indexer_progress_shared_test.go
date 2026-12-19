package indexer

import "sync"

type reporterEvent struct {
	stage          string
	current, total int
}

type recordingReporter struct {
	mu     sync.Mutex
	events []reporterEvent
}

func (r *recordingReporter) Report(stage string, current, total int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, reporterEvent{stage, current, total})
}

func (r *recordingReporter) stages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]bool{}
	out := []string{}
	for _, e := range r.events {
		if !seen[e.stage] {
			seen[e.stage] = true
			out = append(out, e.stage)
		}
	}
	return out
}
