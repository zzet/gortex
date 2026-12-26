package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
)

// SavedScope is a named, persisted set of repository prefixes — a reusable
// slice of a multi-repo workspace that query tools accept by name instead
// of re-specifying repo filters on every call.
type SavedScope struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Repos       []string `json:"repos"`
	// Paths narrows a scope below the repository grain to a set of
	// sub-paths -- the monorepo-service slice (services/billing,
	// libs/auth). Anchored, slash-segment-normalised prefixes
	// relative to each repo root. Empty (the back-compatible default)
	// means the scope is repo-level only -- an existing scopes.json
	// without this field decodes cleanly.
	Paths []string `json:"paths,omitempty"`
}

// scopeStore is a small registry of SavedScopes backed by the SQLite
// sidecar DB. It survives daemon restarts. Scopes are global (not
// repo-scoped). The in-memory byName map mirrors the scopes table so
// reads stay lock-cheap; mutations write through to the sidecar. All
// exported methods are safe for concurrent use.
type scopeStore struct {
	mu      sync.Mutex
	sidecar *persistence.SidecarStore
	byName  map[string]SavedScope
	// legacyPath / sidecarPath are what an open (or a retry of a failed one)
	// needs; loaded records that byName has been hydrated from the store.
	// A first load that failed leaves loaded false, so the next lookup
	// retries it instead of serving an empty scope list until restart.
	legacyPath  string
	sidecarPath string
	loaded      bool
	openErr     error
	logger      *zap.Logger
}

// scopesFilePath returns the legacy on-disk location of the saved-scope
// store, honouring GORTEX_SCOPES_PATH (used by tests) over the cache
// default. The sidecar DB lives next to it (<dir>/sidecar.sqlite); a
// pre-existing scopes.json at this path is imported once, then renamed
// to scopes.json.bak.
func scopesFilePath() string {
	if p := strings.TrimSpace(os.Getenv("GORTEX_SCOPES_PATH")); p != "" {
		return p
	}
	return filepath.Join(platform.OSCacheDir(), "scopes.json")
}

// newScopeStore builds a store whose sidecar DB lives next to the given
// legacy scopes.json path. Any scopes.json present is imported once,
// then the in-memory map is hydrated from the sidecar. A nil sidecar
// (open failure) yields an in-memory-only store.
func newScopeStore(legacyPath string, logger *zap.Logger) *scopeStore {
	st := &scopeStore{
		byName:      map[string]SavedScope{},
		legacyPath:  legacyPath,
		sidecarPath: persistence.DefaultSidecarPath(filepath.Dir(legacyPath)),
		logger:      logger,
	}
	st.syncLocked()
	return st
}

// newScopeStoreFromSidecar builds a scope store bound to an already-open
// sidecar, importing legacyPath/scopes.json once. Used by the daemon
// path where the sidecar is opened once and shared.
func newScopeStoreFromSidecar(sidecar *persistence.SidecarStore, legacyPath string, logger *zap.Logger) *scopeStore {
	st := &scopeStore{sidecar: sidecar, byName: map[string]SavedScope{}, legacyPath: legacyPath, logger: logger}
	st.syncLocked()
	return st
}

// syncLocked opens the store when there is not one yet — a first open may
// have failed transiently, and OpenSidecar caches only successful opens —
// imports a legacy scopes.json once, then hydrates the in-memory map. The
// hydration is repeated on the next call when it failed (loaded stays
// false), so a store that could not be read does not report an empty scope
// list for the rest of the process. Callers hold st.mu (or are the
// constructor, before the store is shared).
func (st *scopeStore) syncLocked() {
	if st.sidecar == nil && st.sidecarPath != "" {
		sidecar, err := persistence.OpenSidecar(st.sidecarPath)
		if err != nil || sidecar == nil {
			if err == nil {
				err = fmt.Errorf("scope sidecar unavailable at %s", st.sidecarPath)
			}
			if st.openErr == nil {
				st.warn("open scope store sidecar failed", zap.String("path", st.sidecarPath), zap.Error(err))
			}
			st.openErr = err
			return
		}
		st.sidecar = sidecar
		st.openErr = nil
	}
	if st.sidecar == nil || st.loaded {
		return
	}
	if err := st.sidecar.MigrateLegacyScopes(st.legacyPath); err != nil {
		st.warn("migrate legacy scopes failed", zap.Error(err))
	}
	rows, err := st.sidecar.LoadScopes()
	if err != nil {
		st.warn("load saved scopes failed", zap.Error(err))
		return
	}
	for _, r := range rows {
		if r.Name != "" {
			st.byName[r.Name] = SavedScope{Name: r.Name, Description: r.Description, Repos: r.Repos, Paths: r.Paths}
		}
	}
	st.loaded = true
}

func (st *scopeStore) warn(msg string, fields ...zap.Field) {
	if st.logger != nil {
		st.logger.Warn(msg, fields...)
	}
}

func (st *scopeStore) get(name string) (SavedScope, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.syncLocked()
	sc, ok := st.byName[name]
	return sc, ok
}

func (st *scopeStore) list() []SavedScope {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.syncLocked()
	out := make([]SavedScope, 0, len(st.byName))
	for _, sc := range st.byName {
		out = append(out, sc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (st *scopeStore) put(sc SavedScope) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.syncLocked()
	if st.openErr != nil {
		return st.openErr
	}
	if st.sidecar != nil {
		if err := st.sidecar.UpsertScope(persistence.ScopeRow{
			Name: sc.Name, Description: sc.Description, Repos: sc.Repos, Paths: sc.Paths,
		}); err != nil {
			return err
		}
	}
	st.byName[sc.Name] = sc
	return nil
}

func (st *scopeStore) remove(name string) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.syncLocked()
	if _, ok := st.byName[name]; !ok {
		return false, nil
	}
	if st.openErr != nil {
		return false, st.openErr
	}
	if st.sidecar != nil {
		if err := st.sidecar.DeleteScope(name); err != nil {
			return false, err
		}
	}
	delete(st.byName, name)
	return true, nil
}

// scopeStoreOrInit lazily constructs the per-server saved-scope store.
func (s *Server) scopeStoreOrInit() *scopeStore {
	s.scopesOnce.Do(func() {
		s.scopes = newScopeStore(scopesFilePath(), s.logger)
	})
	return s.scopes
}

// lookupScope returns the named saved scope.
func (s *Server) lookupScope(name string) (SavedScope, bool) {
	return s.scopeStoreOrInit().get(name)
}

// scopeRepoSet expands a saved scope into a repo-prefix allow-set.
func (s *Server) scopeRepoSet(sc SavedScope) map[string]bool {
	out := make(map[string]bool, len(sc.Repos))
	for _, r := range sc.Repos {
		if r = strings.TrimSpace(r); r != "" {
			out[r] = true
		}
	}
	return out
}
