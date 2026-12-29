package serverstack

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A detached start waits for this report, so it has to come when the store is
// open and not when the whole server is built, which can take many seconds.
func TestNewSharedServerReportsTheStoreBeforeBuildingTheRest(t *testing.T) {
	base := t.TempDir()
	for _, env := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
		t.Setenv(env, filepath.Join(base, env))
	}
	storePath := filepath.Join(base, "store.sqlite")
	const built = "serverstack: semantic enrichment enabled"

	var phases []store_sqlite.MigrationPhase
	var builtAtReport, builtAtEnd int
	start := func() (*SharedServer, error) {
		core, logs := observer.New(zap.InfoLevel)
		phases, builtAtReport = nil, 0
		conf := config.Default()
		conf.Semantic.Enabled = true
		ss, err := NewSharedServer(SharedServerConfig{
			Lifecycle:   LifecycleDaemon,
			BackendPath: storePath,
			Config:      conf,
			Logger:      zap.New(core),
			Embedder:    EmbedderRequest{FlagChanged: true, FlagEnabled: false},
			SideStores:  SideStores{NotebookPath: filepath.Join(base, "notebook")},
			SavingsPath: filepath.Join(base, "savings.sqlite"), SavingsLegacyJSON: filepath.Join(base, "savings.json"),
			MigrationObserver: func(p store_sqlite.MigrationProgress) {
				phases = append(phases, p.Phase)
				if p.Phase == store_sqlite.MigrationStoreOpened {
					builtAtReport += logs.FilterMessage(built).Len()
				}
			},
		})
		builtAtEnd = logs.FilterMessage(built).Len()
		return ss, err
	}

	ss, err := start()
	if err != nil {
		t.Fatal(err)
	}
	if err := ss.Close(); err != nil {
		t.Fatal(err)
	}
	if n := len(phases); n == 0 || phases[n-1] != store_sqlite.MigrationStoreOpened {
		t.Fatalf("phases = %v, want the opened store last", phases)
	}
	if builtAtReport != 0 || builtAtEnd != 1 {
		t.Fatalf("semantic providers were set up %d times before the report and %d times in all, want 0 and 1", builtAtReport, builtAtEnd)
	}

	db, err := sql.Open("sqlite", storePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 9999"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if ss, err := start(); err == nil {
		_ = ss.Close()
		t.Fatal("a store of a newer version was opened")
	}
	if slices.Contains(phases, store_sqlite.MigrationStoreOpened) {
		t.Fatalf("phases = %v: a refused store was reported as open", phases)
	}
}
