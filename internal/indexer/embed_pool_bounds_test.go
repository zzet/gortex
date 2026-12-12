package indexer

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// The message the concurrent embedding pool logs once its workers are
// started, and the one a failed preparation logs when it keeps the previous
// vector publication. Both are what an operator watches in the daemon log.
const (
	embedPoolLogMessage    = "embedding vector index with a concurrent API pool"
	embedPrepareFailureLog = "vector index preparation failed; retaining previous vector publication"
)

// shortenEmbedChunkTimeout lowers the per-attempt chunk deadline for one
// test. The pool reads it only while prepareVectorPlan runs, which has
// returned before the cleanup restores it.
func shortenEmbedChunkTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	previous := embedChunkTimeout
	embedChunkTimeout = d
	t.Cleanup(func() { embedChunkTimeout = previous })
}

// poolLogTime returns when the pool logged that its workers were started.
func poolLogTime(t *testing.T, logs *observer.ObservedLogs) time.Time {
	t.Helper()
	entries := logs.FilterMessage(embedPoolLogMessage).All()
	if len(entries) != 1 {
		t.Fatalf("pool log line appeared %d times, want once", len(entries))
	}
	return entries[0].Time
}

// firstArrival records when a server first saw a request. The handler and the
// test meet only through the network, which the race detector does not treat
// as synchronisation, so the instant is read and written under a mutex.
type firstArrival struct {
	mu sync.Mutex
	at time.Time
}

func (f *firstArrival) mark() {
	f.mu.Lock()
	if f.at.IsZero() {
		f.at = time.Now()
	}
	f.mu.Unlock()
}

func (f *firstArrival) get() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.at
}

// newObservedEmbedIndexer is an Indexer for repository "repo" whose log is
// captured, with the embedding caps raised above the test corpus.
func newObservedEmbedIndexer(t *testing.T, emb embedding.Provider, g *graph.Graph) (*Indexer, *observer.ObservedLogs) {
	t.Helper()
	t.Setenv("GORTEX_EMBEDDINGS_MAX_SYMBOLS", "")
	core, logs := observer.New(zapcore.InfoLevel)
	idx := New(g, parser.NewRegistry(), config.Default().Index, zap.New(core))
	idx.SetRepoPrefix("repo")
	idx.SetEmbedder(emb)
	idx.SetEmbeddingAPIConcurrency(4)
	idx.SetEmbeddingMaxSymbols(400_000)
	return idx, logs
}

// embeddingAPIServer answers embedding requests in the Ollama (/api/embed)
// or OpenAI (/v1/embeddings) shape with one valid four-wide vector per
// input, and records when the first request carrying the indexer's texts
// arrived (probeText marks the startup width probe).
type embeddingAPIServer struct {
	probeText string

	first    firstArrival
	requests atomic.Int32
}

func (s *embeddingAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Input []string `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Input) != 1 || req.Input[0] != s.probeText {
		s.requests.Add(1)
		s.first.mark()
	}
	vectors := make([][]float32, len(req.Input))
	for i := range vectors {
		vectors[i] = []float32{1, float32(i%7) + 1, 0.5, 0.25}
	}
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/api/embed") {
		_ = json.NewEncoder(w).Encode(struct {
			Embeddings [][]float32 `json:"embeddings"`
		}{vectors})
		return
	}
	type item struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	}
	resp := struct {
		Data []item `json:"data"`
	}{Data: make([]item, len(vectors))}
	for i, vec := range vectors {
		resp.Data[i] = item{Embedding: vec, Index: i}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// #789: a vector plan of roughly 150k texts logged the pool line and then
// sent no request at all. With at least 150k texts through the API provider,
// in both request shapes it speaks, the first embedding request must reach
// the server within a second of the pool log line, and the whole plan must
// complete.
func TestEmbedPoolSendsFirstRequestPromptlyForLargePlan(t *testing.T) {
	const texts = 150_000
	for _, tc := range []struct {
		name string
		// base is the configured api_url; the provider picks the request
		// shape from it.
		base string
		// perChunk is how many requests one 500-text chunk becomes.
		perChunk int32
	}{
		{name: "openai", base: "/v1", perChunk: 1},
		{name: "ollama", base: "/api/", perChunk: 8}, // 64 inputs per request
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &embeddingAPIServer{probeText: "gortex embedding dimension probe"}
			srv := httptest.NewServer(server)
			t.Cleanup(srv.Close)

			provider := embedding.NewAPIProvider(srv.URL+tc.base, "test-embed")
			// The daemon probes the width at startup; doing the same here
			// keeps the pool's workers from learning it concurrently.
			if dims, err := provider.ProbeDimensions(t.Context()); err != nil || dims != 4 {
				t.Fatalf("probe: dims=%d err=%v", dims, err)
			}
			idx, logs := newObservedEmbedIndexer(t, provider, graph.New())

			plan, err := idx.prepareVectorPlan(t.Context(), vectorPlanFunctionNodes(texts))
			if err != nil {
				t.Fatalf("large plan failed: %v", err)
			}
			defer plan.Release()

			logged := poolLogTime(t, logs)
			if server.requests.Load() == 0 {
				t.Fatal("the embedding server received no request")
			}
			if gap := server.first.get().Sub(logged); gap > time.Second {
				t.Fatalf("first embedding request arrived %s after the pool log line, want at most 1s", gap)
			}
			if want := int32(texts/500) * tc.perChunk; server.requests.Load() != want {
				t.Fatalf("server saw %d batch requests, want %d", server.requests.Load(), want)
			}
			if len(plan.items) != texts || plan.dropped != 0 {
				t.Fatalf("plan holds %d vectors (%d dropped), want %d", len(plan.items), plan.dropped, texts)
			}
		})
	}
}

// hungServerEmbedder is an API-backed provider shaped like the real one: it
// posts to a server and bounds each request with its own HTTP client timeout.
// The real provider's 30 s client timeout is a tenth of the 5 min chunk
// timeout; the test keeps that ratio at a smaller scale.
type hungServerEmbedder struct {
	url    string
	client *http.Client
}

func (e *hungServerEmbedder) Concurrent() bool { return true }
func (e *hungServerEmbedder) Dimensions() int  { return 4 }
func (e *hungServerEmbedder) Close() error     { return nil }

func (e *hungServerEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := e.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

func (e *hungServerEmbedder) EmbedBatch(ctx context.Context, _ []string) ([][]float32, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, strings.NewReader(`{"input":[]}`))
	if err != nil {
		return nil, err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("API call: %w", err)
	}
	_ = resp.Body.Close()
	return nil, fmt.Errorf("API error %d", resp.StatusCode)
}

// #789's expected behaviour: an embedding server that accepts requests and
// never answers must end the preparation with "vector index preparation
// failed" within the chunk timeout, keeping the previous publication, rather
// than leaving the index waiting with no log line.
//
// The daemon-status half of the expectation is covered in cmd/gortex by
// TestStatusAnswersWhileTheControllerMutexIsHeld: status answers inside its
// budget while a track (which runs this preparation) holds the controller.
func TestEmbedPoolHungServerFailsWithinChunkTimeout(t *testing.T) {
	const (
		chunkTimeout   = 2 * time.Second
		requestTimeout = chunkTimeout / 10
	)
	shortenEmbedChunkTimeout(t, chunkTimeout)

	release := make(chan struct{})
	var requests atomic.Int32
	var first firstArrival
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		first.mark()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	g := graph.New()
	nodes := vectorPlanFunctionNodes(2_000) // four chunks of 500: the pool runs four workers
	for _, n := range nodes {
		g.AddNode(n)
	}
	emb := &hungServerEmbedder{url: srv.URL + "/v1/embeddings", client: &http.Client{Timeout: requestTimeout}}
	idx, logs := newObservedEmbedIndexer(t, emb, g)

	done := make(chan error, 1)
	var plan *preparedVectorPlan
	go func() {
		var err error
		plan, err = idx.prepareSearchIndexForPublication(t.Context())
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(chunkTimeout + testTimingSlack(10*time.Second)):
		t.Fatal("vector preparation against a hung embedding server never ended")
	}
	finished := time.Now()

	if err != nil || plan != nil {
		t.Fatalf("hung server: plan=%v err=%v, want the previous publication retained (nil, nil)", plan, err)
	}
	if idx.LastVectorBuildError() == nil {
		t.Fatal("the failed preparation left no vector build error")
	}
	if n := len(logs.FilterMessage(embedPrepareFailureLog).All()); n != 1 {
		t.Fatalf("%q logged %d times, want once", embedPrepareFailureLog, n)
	}
	logged := poolLogTime(t, logs)
	if requests.Load() == 0 {
		t.Fatal("the embedding server received no request")
	}
	if gap := first.get().Sub(logged); gap > time.Second {
		t.Fatalf("first request reached the hung server %s after the pool log line, want at most 1s", gap)
	}
	if limit := chunkTimeout + testTimingSlack(500*time.Millisecond); finished.Sub(logged) > limit {
		t.Fatalf("preparation failed %s after the pool log line, want within the chunk timeout (%s, limit %s)",
			finished.Sub(logged), chunkTimeout, limit)
	}
}
