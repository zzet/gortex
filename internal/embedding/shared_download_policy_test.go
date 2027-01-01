package embedding

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func setupIsolatedAppEnv(t *testing.T) {
	t.Helper()
	resetSharedCode(t)
	t.Setenv("GORTEX_POTION", "")
	t.Setenv("GORTEX_POTION_DIR", "")
	t.Setenv("GORTEX_POTION_DOWNLOAD", "")
	t.Setenv("GORTEX_EMBEDDING_OFFLINE", "")
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	originalArgs, originalTransport := os.Args, http.DefaultTransport
	t.Cleanup(func() {
		os.Args = originalArgs
		http.DefaultTransport = originalTransport
	})
	os.Args = []string{"/usr/local/bin/gortex"}
}

func TestSharedCodeEmbedder_DefaultNoDownload(t *testing.T) {
	setupIsolatedAppEnv(t)
	core, logs := observer.New(zapcore.DebugLevel)
	SetLogger(zap.New(core))

	requests := 0
	http.DefaultTransport = potionDownloadTransport(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected network download attempt")
	})

	p := SharedCodeEmbedder()
	if requests != 0 {
		t.Fatalf("default SharedCodeEmbedder() attempted %d network request(s), want 0", requests)
	}
	if _, ok := p.(*StaticProvider); !ok {
		t.Fatalf("default SharedCodeEmbedder() returned %T, want *StaticProvider (baked GloVe fallback)", p)
	}
	if logs.Len() != 0 {
		t.Fatalf("default no-download path logged %d unexpected entries: %+v", logs.Len(), logs.All())
	}
}

func TestSharedCodeEmbedder_OptInDownloadAndFailureLogging(t *testing.T) {
	for _, tc := range []struct {
		name          string
		optInReason   string
		wantReasonLog string
		roundTrip     func(*http.Request) (*http.Response, error)
		wantErrSubstr string
	}{
		{
			name:          "explicit_rerank_embedder_transport_error",
			optInReason:   "search.rerank_embedder: true",
			wantReasonLog: "search.rerank_embedder: true",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return nil, errors.New("dial tcp: network unreachable")
			},
			wantErrSubstr: "network unreachable",
		},
		{
			name:          "local_embeddings_provider_http_503",
			optInReason:   "local embeddings provider",
			wantReasonLog: "local embeddings provider",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body:       io.NopCloser(strings.NewReader("unavailable")),
				}, nil
			},
			wantErrSubstr: "HTTP 503",
		},
		{
			name:          "empty_reason_checksum_mismatch",
			optInReason:   "",
			wantReasonLog: "rerank embedder download enabled",
			roundTrip: func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader([]byte("corrupt payload"))),
				}, nil
			},
			wantErrSubstr: "checksum mismatch",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupIsolatedAppEnv(t)
			core, logs := observer.New(zapcore.InfoLevel)
			SetLogger(zap.New(core))
			SetCodeEmbedderDownloadAllowed(true, tc.optInReason)

			requests := 0
			http.DefaultTransport = potionDownloadTransport(func(req *http.Request) (*http.Response, error) {
				requests++
				return tc.roundTrip(req)
			})

			p := SharedCodeEmbedder()
			if requests != 1 {
				t.Fatalf("download request count = %d, want 1", requests)
			}
			if _, ok := p.(*StaticProvider); !ok {
				t.Fatalf("fallback provider = %T, want *StaticProvider", p)
			}

			downloadLogs := logs.FilterMessage("embedding: downloading rerank model").All()
			if len(downloadLogs) != 1 {
				t.Fatalf("downloading logs = %d, want 1 (all logs: %+v)", len(downloadLogs), logs.All())
			}
			if got := downloadLogs[0].ContextMap()["model"]; got != potionModelRepo {
				t.Errorf("downloading log model = %v, want %q", got, potionModelRepo)
			}
			if got := downloadLogs[0].ContextMap()["reason"]; got != tc.wantReasonLog {
				t.Errorf("downloading log reason = %v, want %q", got, tc.wantReasonLog)
			}

			fallbackLogs := logs.FilterMessage("embedding: rerank model download failed; falling back to baked GloVe vectors").All()
			if len(fallbackLogs) != 1 {
				t.Fatalf("fallback logs = %d, want 1 (all logs: %+v)", len(fallbackLogs), logs.All())
			}
			if fallbackLogs[0].Level != zapcore.WarnLevel {
				t.Errorf("fallback log level = %v, want warn", fallbackLogs[0].Level)
			}
			if got := fallbackLogs[0].ContextMap()["model"]; got != potionModelRepo {
				t.Errorf("fallback log model = %v, want %q", got, potionModelRepo)
			}
			if got := fallbackLogs[0].ContextMap()["reason"]; got != tc.wantReasonLog {
				t.Errorf("fallback log reason = %v, want %q", got, tc.wantReasonLog)
			}
			if errStr, _ := fallbackLogs[0].ContextMap()["error"].(string); !strings.Contains(errStr, tc.wantErrSubstr) {
				t.Errorf("fallback log error = %q, want substring %q", errStr, tc.wantErrSubstr)
			}
		})
	}
}

func TestSharedCodeEmbedder_EnvOptOutsOverrideOptIn(t *testing.T) {
	for _, tc := range []struct {
		name           string
		envKey, envVal string
		wantSkipLog    bool
		wantReasonSub  string
	}{
		{"potion_zero", "GORTEX_POTION", "0", false, ""},
		{"potion_false", "GORTEX_POTION", "false", false, ""},
		{"potion_off", "GORTEX_POTION", " OFF ", false, ""},
		{"download_zero", "GORTEX_POTION_DOWNLOAD", "0", true, "GORTEX_POTION_DOWNLOAD"},
		{"download_false", "GORTEX_POTION_DOWNLOAD", "false", true, "GORTEX_POTION_DOWNLOAD"},
		{"download_off", "GORTEX_POTION_DOWNLOAD", "OFF", true, "GORTEX_POTION_DOWNLOAD"},
		{"offline_one", "GORTEX_EMBEDDING_OFFLINE", "1", true, "GORTEX_EMBEDDING_OFFLINE"},
		{"offline_true", "GORTEX_EMBEDDING_OFFLINE", "true", true, "GORTEX_EMBEDDING_OFFLINE"},
		{"offline_on", "GORTEX_EMBEDDING_OFFLINE", "on", true, "GORTEX_EMBEDDING_OFFLINE"},
		{"offline_yes", "GORTEX_EMBEDDING_OFFLINE", " YES ", true, "GORTEX_EMBEDDING_OFFLINE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupIsolatedAppEnv(t)
			t.Setenv(tc.envKey, tc.envVal)
			core, logs := observer.New(zapcore.InfoLevel)
			SetLogger(zap.New(core))
			SetCodeEmbedderDownloadAllowed(true, "search.rerank_embedder: true")

			requests := 0
			http.DefaultTransport = potionDownloadTransport(func(*http.Request) (*http.Response, error) {
				requests++
				return nil, errors.New("unexpected network download")
			})

			p := SharedCodeEmbedder()
			if requests != 0 {
				t.Fatalf("%s=%q attempted %d network request(s), want 0", tc.envKey, tc.envVal, requests)
			}
			if _, ok := p.(*StaticProvider); !ok {
				t.Fatalf("provider = %T, want *StaticProvider", p)
			}
			if n := logs.FilterMessage("embedding: downloading rerank model").Len(); n != 0 {
				t.Errorf("downloading log emitted %d times despite %s=%q", n, tc.envKey, tc.envVal)
			}
			skipLogs := logs.FilterMessage("embedding: rerank model download skipped; falling back to baked GloVe vectors").All()
			if tc.wantSkipLog {
				if len(skipLogs) != 1 {
					t.Fatalf("skip logs = %d, want 1 (all logs: %+v)", len(skipLogs), logs.All())
				}
				if got := skipLogs[0].ContextMap()["model"]; got != potionModelRepo {
					t.Errorf("skip log model = %v, want %q", got, potionModelRepo)
				}
				if got, _ := skipLogs[0].ContextMap()["reason"].(string); !strings.Contains(got, tc.wantReasonSub) {
					t.Errorf("skip log reason = %q, want substring %q", got, tc.wantReasonSub)
				}
			} else if len(skipLogs) != 0 {
				t.Errorf("unexpected skip logs for %s=%q: %+v", tc.envKey, tc.envVal, skipLogs)
			}
		})
	}
}

func TestSharedCodeEmbedder_TestBinarySkipsDownloadWithoutDownloadingLog(t *testing.T) {
	setupIsolatedAppEnv(t)
	os.Args = []string{"/tmp/pkg.test"}
	core, logs := observer.New(zapcore.InfoLevel)
	SetLogger(zap.New(core))
	SetCodeEmbedderDownloadAllowed(true, "embeddings enabled")

	requests := 0
	http.DefaultTransport = potionDownloadTransport(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected network download")
	})

	p := SharedCodeEmbedder()
	if requests != 0 {
		t.Fatalf("test binary attempted %d network request(s), want 0", requests)
	}
	if _, ok := p.(*StaticProvider); !ok {
		t.Fatalf("provider = %T, want *StaticProvider", p)
	}
	if n := logs.FilterMessage("embedding: downloading rerank model").Len(); n != 0 {
		t.Errorf("test binary must not log downloading")
	}
	skipLogs := logs.FilterMessage("embedding: rerank model download skipped; falling back to baked GloVe vectors").All()
	if len(skipLogs) != 1 {
		t.Fatalf("skip logs = %d, want 1", len(skipLogs))
	}
	if got, _ := skipLogs[0].ContextMap()["reason"].(string); !strings.Contains(got, "test binaries") {
		t.Errorf("skip log reason = %q, want test binaries", got)
	}
}

func TestSharedCodeEmbedder_ConfigureDisabledBeatsDownloadOptIn(t *testing.T) {
	setupIsolatedAppEnv(t)
	requests := 0
	http.DefaultTransport = potionDownloadTransport(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected network download")
	})

	ConfigureCodeEmbedder(false, true, "embeddings enabled")
	if got := SharedCodeEmbedder(); got != nil {
		t.Fatalf("disabled channel returned %T, want nil", got)
	}
	if requests != 0 {
		t.Fatalf("disabled channel attempted %d network request(s), want 0", requests)
	}
}

func TestSharedCodeEmbedder_LocalModelAndCorruptLocalFallback(t *testing.T) {
	t.Run("local_model_loads_without_download_opt_in", func(t *testing.T) {
		setupIsolatedAppEnv(t)
		dir := t.TempDir()
		writeTestTokenizer(t, dir, map[string]int{"[UNK]": 0, "hello": 1})
		writeTestWeights(t, dir, [][]float32{{1, 0}, {0, 1}})
		t.Setenv("GORTEX_POTION_DIR", dir)

		requests := 0
		http.DefaultTransport = potionDownloadTransport(func(*http.Request) (*http.Response, error) {
			requests++
			return nil, errors.New("unexpected network download")
		})

		p := SharedCodeEmbedder()
		if requests != 0 {
			t.Fatalf("local model attempted %d network request(s), want 0", requests)
		}
		if _, ok := p.(*PotionProvider); !ok {
			t.Fatalf("provider = %T, want *PotionProvider", p)
		}

		// GORTEX_POTION=0 overrides even a local model.
		resetSharedCode(t)
		t.Setenv("GORTEX_POTION", "0")
		p2 := SharedCodeEmbedder()
		if _, ok := p2.(*StaticProvider); !ok {
			t.Fatalf("with GORTEX_POTION=0, provider = %T, want *StaticProvider", p2)
		}

		// Explicit disable overrides even a local model.
		resetSharedCode(t)
		ConfigureCodeEmbedder(false, false, "")
		if got := SharedCodeEmbedder(); got != nil {
			t.Fatalf("with channel disabled, provider = %T, want nil", got)
		}
	})

	t.Run("corrupt_local_model_logs_warn_and_falls_back", func(t *testing.T) {
		setupIsolatedAppEnv(t)
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, potionTokenizerFile), []byte("{bad json"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, potionWeightsFile), []byte("bad"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GORTEX_POTION_DIR", dir)
		core, logs := observer.New(zapcore.InfoLevel)
		SetLogger(zap.New(core))
		SetCodeEmbedderDownloadAllowed(true, "search.rerank_embedder: true")

		requests := 0
		http.DefaultTransport = potionDownloadTransport(func(*http.Request) (*http.Response, error) {
			requests++
			return nil, errors.New("unexpected network download")
		})

		p := SharedCodeEmbedder()
		if requests != 0 {
			t.Fatalf("corrupt local dir attempted %d network request(s), want 0", requests)
		}
		if _, ok := p.(*StaticProvider); !ok {
			t.Fatalf("provider = %T, want *StaticProvider", p)
		}
		warnLogs := logs.FilterMessage("embedding: failed to load local rerank model; falling back to baked GloVe vectors").All()
		if len(warnLogs) != 1 {
			t.Fatalf("corrupt-local warn logs = %d, want 1", len(warnLogs))
		}
		if got := warnLogs[0].ContextMap()["model"]; got != potionModelRepo {
			t.Errorf("warn log model = %v, want %q", got, potionModelRepo)
		}
	})
}

func TestSharedCodeEmbedder_PolicyChangeInvalidatesCache(t *testing.T) {
	setupIsolatedAppEnv(t)
	requests := 0
	http.DefaultTransport = potionDownloadTransport(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("offline")
	})

	// First call under default policy caches StaticProvider with 0 requests.
	if _, ok := SharedCodeEmbedder().(*StaticProvider); !ok {
		t.Fatal("want StaticProvider under default policy")
	}
	if requests != 0 {
		t.Fatalf("requests = %d, want 0", requests)
	}

	// Enabling download opt-in invalidates the cached provider so the next call attempts fetch.
	SetCodeEmbedderDownloadAllowed(true, "search.rerank_embedder: true")
	if _, ok := SharedCodeEmbedder().(*StaticProvider); !ok {
		t.Fatal("want StaticProvider fallback after failed fetch")
	}
	if requests != 1 {
		t.Fatalf("requests after opt-in = %d, want 1", requests)
	}

	// Disabling download opt-in again invalidates cache and makes 0 requests.
	SetCodeEmbedderDownloadAllowed(false, "")
	if _, ok := SharedCodeEmbedder().(*StaticProvider); !ok {
		t.Fatal("want StaticProvider after opt-out")
	}
	if requests != 1 {
		t.Fatalf("requests after opt-out = %d, want still 1", requests)
	}
}

func TestIsTestExecutable_EmptyArgsAndSetLoggerNil(t *testing.T) {
	if isTestExecutable(nil) || isTestExecutable([]string{}) {
		t.Fatal("empty args must not be treated as a test executable")
	}
	SetLogger(nil)
	sharedCodeLogger.Load().Info("nop logger must not panic")
}

func TestClearLogger_OnlyClearsMatchingLogger(t *testing.T) {
	resetSharedCode(t)

	core1, _ := observer.New(zapcore.InfoLevel)
	core2, _ := observer.New(zapcore.InfoLevel)
	l1 := zap.New(core1)
	l2 := zap.New(core2)

	SetLogger(l1)
	SetLogger(l2)

	// Clearing an older logger must not clobber the newer one.
	ClearLogger(l1)
	if got := sharedCodeLogger.Load(); got != l2 {
		t.Fatalf("ClearLogger(older) clobbered newer logger: got %p, want %p", got, l2)
	}

	// Clearing nil is a no-op.
	ClearLogger(nil)
	if got := sharedCodeLogger.Load(); got != l2 {
		t.Fatalf("ClearLogger(nil) changed logger: got %p, want %p", got, l2)
	}

	// Clearing the active logger restores nopCodeLogger.
	ClearLogger(l2)
	if got := sharedCodeLogger.Load(); got != nopCodeLogger {
		t.Fatalf("ClearLogger(active) = %p, want nopCodeLogger %p", got, nopCodeLogger)
	}
}
