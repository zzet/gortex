package indexer

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// poolEmbedder is a fake API-style embedding provider for the pool
// tests. It reports Concurrent() == true so embedAllChunks picks the
// parallel path, records the peak number of EmbedBatch calls running
// at once, and embeds each text to a deterministic vector derived from
// the text so callers can assert results landed at the right index.
type poolEmbedder struct {
	mu       sync.Mutex
	inFlight int
	peak     int
	calls    int32
	// delay, when set, makes every EmbedBatch sleep so concurrent
	// calls genuinely overlap and the peak measurement is meaningful.
	delay time.Duration
	// failOnText, when non-empty, makes EmbedBatch return an error for
	// any batch containing that exact text — the error-injection hook.
	failOnText string
}

func (p *poolEmbedder) Concurrent() bool { return true }
func (p *poolEmbedder) Dimensions() int  { return 3 }
func (p *poolEmbedder) Close() error     { return nil }

func (p *poolEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	out, err := p.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return out[0], nil
}

func (p *poolEmbedder) EmbedBatch(_ context.Context, texts []string) ([][]float32, error) {
	atomic.AddInt32(&p.calls, 1)
	p.mu.Lock()
	p.inFlight++
	if p.inFlight > p.peak {
		p.peak = p.inFlight
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.inFlight--
		p.mu.Unlock()
	}()

	if p.delay > 0 {
		time.Sleep(p.delay)
	}

	out := make([][]float32, len(texts))
	for i, txt := range texts {
		if p.failOnText != "" && txt == p.failOnText {
			return nil, fmt.Errorf("poolEmbedder: injected failure on %q", txt)
		}
		// Vector encodes the text's numeric suffix so a caller can
		// verify the result landed at the matching index.
		out[i] = []float32{textToScalar(txt), 0, 0}
	}
	return out, nil
}

// textToScalar maps "t<N>" to N as a float32 so each embedded text has
// a unique, position-revealing vector.
func textToScalar(txt string) float32 {
	if len(txt) > 1 && txt[0] == 't' {
		if n, err := strconv.Atoi(txt[1:]); err == nil {
			return float32(n)
		}
	}
	return -1
}
