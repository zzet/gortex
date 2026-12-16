package serverstack

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/embedding"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestNewSharedServer_RerankEmbedderDownloadPolicy(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name               string
		rerankEmbedder     *bool
		embeddingEnabled   *bool
		embeddingProvider  string
		embeddingAPIURL    string
		embedderReq        EmbedderRequest
		env                map[string]string
		wantRequests       int
		wantNilProvider    bool
		wantDownloadReason string
		wantSkipSubstr     string
	}{
		{
			name:         "default_embeddings_disabled_no_download",
			wantRequests: 0,
		},
		{
			name:               "explicit_rerank_embedder_true_with_embeddings_disabled",
			rerankEmbedder:     &on,
			embeddingEnabled:   &off,
			wantRequests:       1,
			wantDownloadReason: "search.rerank_embedder: true",
		},
		{
			name:             "unset_rerank_embedder_with_static_embeddings_enabled_by_config_no_download",
			embeddingEnabled: &on,
			wantRequests:     0,
		},
		{
			name:         "unset_rerank_embedder_with_static_embeddings_enabled_by_flag_no_download",
			embedderReq:  EmbedderRequest{FlagChanged: true, FlagEnabled: true},
			wantRequests: 0,
		},
		{
			name:              "unset_rerank_embedder_with_api_provider_no_download",
			embeddingProvider: "api",
			embeddingAPIURL:   "http://localhost:11434",
			wantRequests:      0,
		},
		{
			name:         "unset_rerank_embedder_with_api_flag_url_no_download",
			embedderReq:  EmbedderRequest{FlagURL: "http://localhost:11434"},
			wantRequests: 0,
		},
		{
			name:              "unset_rerank_embedder_with_local_provider_overridden_by_api_url_no_download",
			embeddingProvider: "local",
			embedderReq:       EmbedderRequest{FlagURL: "http://localhost:11434"},
			wantRequests:      0,
		},
		{
			name:              "unset_rerank_embedder_with_local_provider_disabled_by_config_no_download",
			embeddingEnabled:  &off,
			embeddingProvider: "local",
			wantRequests:      0,
		},
		{
			name:               "unset_rerank_embedder_with_local_provider_allows_download",
			embeddingProvider:  "local",
			wantRequests:       1,
			wantDownloadReason: "local embeddings provider",
		},
		{
			name:               "unset_rerank_embedder_with_local_provider_and_flag_allows_download",
			embeddingProvider:  "local",
			embedderReq:        EmbedderRequest{FlagChanged: true, FlagEnabled: true},
			wantRequests:       1,
			wantDownloadReason: "local embeddings provider",
		},
		{
			name:              "explicit_rerank_embedder_false_with_local_provider",
			rerankEmbedder:    &off,
			embeddingProvider: "local",
			wantRequests:      0,
			wantNilProvider:   true,
		},
		{
			name:              "unset_rerank_embedder_with_local_provider_and_GORTEX_EMBEDDING_OFFLINE_1",
			embeddingProvider: "local",
			env:               map[string]string{"GORTEX_EMBEDDING_OFFLINE": "1"},
			wantRequests:      0,
			wantSkipSubstr:    "GORTEX_EMBEDDING_OFFLINE",
		},
		{
			name:           "opt_in_with_GORTEX_POTION_DOWNLOAD_0",
			rerankEmbedder: &on,
			env:            map[string]string{"GORTEX_POTION_DOWNLOAD": "0"},
			wantRequests:   0,
			wantSkipSubstr: "GORTEX_POTION_DOWNLOAD",
		},
		{
			name:           "opt_in_with_GORTEX_POTION_0",
			rerankEmbedder: &on,
			env:            map[string]string{"GORTEX_POTION": "0"},
			wantRequests:   0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			home := filepath.Join(base, "home")
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
			t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
			t.Setenv("GORTEX_EMBEDDINGS", "")
			t.Setenv("GORTEX_EMBEDDINGS_URL", "")
			t.Setenv("GORTEX_POTION", "")
			t.Setenv("GORTEX_POTION_DIR", "")
			t.Setenv("GORTEX_POTION_DOWNLOAD", "")
			t.Setenv("GORTEX_EMBEDDING_OFFLINE", "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			originalArgs, originalTransport := os.Args, http.DefaultTransport
			t.Cleanup(func() {
				os.Args = originalArgs
				http.DefaultTransport = originalTransport
				embedding.SetLogger(nil)
				embedding.ConfigureCodeEmbedder(true, false, "")
			})
			os.Args = []string{"/usr/local/bin/gortex"}

			var potionRequests atomic.Int32
			http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL != nil && strings.Contains(req.URL.String(), "potion-code-16M-v2") {
					potionRequests.Add(1)
				}
				return nil, errors.New("offline test sentinel")
			})

			// Start from a clean process-wide code-embedder state.
			embedding.ConfigureCodeEmbedder(false, false, "")

			core, logs := observer.New(zapcore.InfoLevel)
			conf := config.Default()
			conf.Semantic.Enabled = false
			conf.Search.RerankEmbedder = tc.rerankEmbedder
			conf.Embedding.Enabled = tc.embeddingEnabled
			conf.Embedding.Provider = tc.embeddingProvider
			conf.Embedding.APIURL = tc.embeddingAPIURL

			stack, err := NewSharedServer(SharedServerConfig{
				Lifecycle:         LifecycleDaemon,
				BackendPath:       filepath.Join(base, "store.sqlite"),
				Config:            conf,
				Global:            &config.GlobalConfig{},
				Logger:            zap.New(core),
				Embedder:          tc.embedderReq,
				SavingsPath:       filepath.Join(base, "savings.sqlite"),
				SavingsLegacyJSON: filepath.Join(base, "savings.json"),
			})
			if err != nil {
				t.Fatalf("NewSharedServer: %v", err)
			}
			t.Cleanup(func() { _ = stack.Close() })

			p := embedding.SharedCodeEmbedder()
			if got := int(potionRequests.Load()); got != tc.wantRequests {
				t.Fatalf("potion download requests = %d, want %d", got, tc.wantRequests)
			}
			if tc.wantNilProvider {
				if p != nil {
					t.Fatalf("SharedCodeEmbedder() = %T, want nil", p)
				}
			} else if _, ok := p.(*embedding.StaticProvider); !ok {
				t.Fatalf("SharedCodeEmbedder() = %T, want *embedding.StaticProvider", p)
			}

			dlLogs := logs.FilterMessage("embedding: downloading rerank model").All()
			fbLogs := logs.FilterMessage("embedding: rerank model download failed; falling back to baked GloVe vectors").All()
			skipLogs := logs.FilterMessage("embedding: rerank model download skipped; falling back to baked GloVe vectors").All()

			if tc.wantDownloadReason != "" {
				if len(dlLogs) != 1 {
					t.Fatalf("downloading logs = %d, want 1", len(dlLogs))
				}
				if got := dlLogs[0].ContextMap()["model"]; got != "minishlab/potion-code-16M-v2" {
					t.Errorf("downloading log model = %v, want minishlab/potion-code-16M-v2", got)
				}
				if got := dlLogs[0].ContextMap()["reason"]; got != tc.wantDownloadReason {
					t.Errorf("downloading log reason = %v, want %q", got, tc.wantDownloadReason)
				}
				if len(fbLogs) != 1 {
					t.Fatalf("fallback logs = %d, want 1", len(fbLogs))
				}
				if got := fbLogs[0].ContextMap()["model"]; got != "minishlab/potion-code-16M-v2" {
					t.Errorf("fallback log model = %v, want minishlab/potion-code-16M-v2", got)
				}
				if errStr, _ := fbLogs[0].ContextMap()["error"].(string); !strings.Contains(errStr, "offline test sentinel") {
					t.Errorf("fallback log error = %q, want offline test sentinel", errStr)
				}
			} else {
				if len(dlLogs) != 0 || len(fbLogs) != 0 {
					t.Errorf("unexpected download/fallback logs: dl=%d fb=%d", len(dlLogs), len(fbLogs))
				}
			}

			if tc.wantSkipSubstr != "" {
				if len(skipLogs) != 1 {
					t.Fatalf("skip logs = %d, want 1", len(skipLogs))
				}
				if got, _ := skipLogs[0].ContextMap()["reason"].(string); !strings.Contains(got, tc.wantSkipSubstr) {
					t.Errorf("skip log reason = %q, want substring %q", got, tc.wantSkipSubstr)
				}
			} else if len(skipLogs) != 0 {
				t.Errorf("unexpected skip logs: %+v", skipLogs)
			}
		})
	}
}

func TestSharedServerClose_ReleasesCodeEmbedderLoggerWithoutClobberingNewerServer(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("GORTEX_POTION", "")
	t.Setenv("GORTEX_POTION_DIR", "")
	t.Setenv("GORTEX_POTION_DOWNLOAD", "0")
	t.Setenv("GORTEX_EMBEDDING_OFFLINE", "")

	originalArgs := os.Args
	t.Cleanup(func() {
		os.Args = originalArgs
		embedding.SetLogger(nil)
		embedding.ConfigureCodeEmbedder(true, false, "")
	})
	os.Args = []string{"/usr/local/bin/gortex"}

	newStack := func(sub string, logger *zap.Logger) *SharedServer {
		t.Helper()
		dir := filepath.Join(base, sub)
		on := true
		conf := config.Default()
		conf.Semantic.Enabled = false
		conf.Search.RerankEmbedder = &on
		s, err := NewSharedServer(SharedServerConfig{
			Lifecycle:         LifecycleOneshot,
			BackendPath:       filepath.Join(dir, "store.sqlite"),
			Config:            conf,
			Global:            &config.GlobalConfig{},
			Logger:            logger,
			SavingsPath:       filepath.Join(dir, "savings.sqlite"),
			SavingsLegacyJSON: filepath.Join(dir, "savings.json"),
		})
		if err != nil {
			t.Fatalf("NewSharedServer(%s): %v", sub, err)
		}
		return s
	}

	core1, logs1 := observer.New(zapcore.InfoLevel)
	core2, logs2 := observer.New(zapcore.InfoLevel)
	s1 := newStack("s1", zap.New(core1))
	s2 := newStack("s2", zap.New(core2))

	// Closing s1 must not clear s2's active logger.
	if err := s1.Close(); err != nil {
		t.Fatalf("s1.Close: %v", err)
	}
	embedding.SetCodeEmbedderEnabled(false)
	embedding.ConfigureCodeEmbedder(true, true, "search.rerank_embedder: true")
	_ = embedding.SharedCodeEmbedder()
	if n := logs2.FilterMessage("embedding: rerank model download skipped; falling back to baked GloVe vectors").Len(); n != 1 {
		t.Fatalf("s2 logger after s1.Close received %d skip logs, want 1", n)
	}
	if n := logs1.FilterMessage("embedding: rerank model download skipped; falling back to baked GloVe vectors").Len(); n != 0 {
		t.Fatalf("closed s1 logger received %d skip logs, want 0", n)
	}

	// Closing s2 clears its logger so subsequent embedding logs no longer hit s2.
	if err := s2.Close(); err != nil {
		t.Fatalf("s2.Close: %v", err)
	}
	embedding.SetCodeEmbedderEnabled(false)
	embedding.ConfigureCodeEmbedder(true, true, "search.rerank_embedder: true")
	_ = embedding.SharedCodeEmbedder()
	if n := logs2.FilterMessage("embedding: rerank model download skipped; falling back to baked GloVe vectors").Len(); n != 1 {
		t.Fatalf("closed s2 logger received additional skip logs: total=%d, want 1", n)
	}
}
