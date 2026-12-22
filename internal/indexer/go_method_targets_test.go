package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A Go method call goes to the method of its receiver's own type, directly or
// by embedding, or stays unresolved. Every caller is a function of its own;
// want maps it to the target, "" for unresolved.
func TestGoMethodCallTargets(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod": "module example.com/app\n",
		// Methods that share a name with every call below, on types no call is on.
		"go-renamed/r.go": "package renamed\ntype Mixed struct{}\nfunc (Mixed) Mingle() {}\n",
		"other/other.go": `package other
import "example.com/app/store"
type Decoy struct{}
func (Decoy) Lookup() {}
func (Decoy) DeepCopy() {}
func (Decoy) Promoted() {}
func (Decoy) Write() {}
func (Decoy) Missing() {}
func (Decoy) Twice() {}
func (Decoy) internal() {}
type Store struct{}
func (Store) Lookup() {}
func Named() { store.Open() }
type Engine struct{}
func NewEngine() *Machine { return nil }
type Machine struct{}
func (*Machine) Start() {}
type Result struct{}
func (Result) Only() {}
`,
		"far/far.go": `package far
type Far struct{}
func (Far) Near() {}
`,
		"other/other_test.go": `package other
type fakeStore struct{}
func (fakeStore) Get() {}
func (fakeStore) Put() {}
func (fakeStore) OnlyInTest() {}
`,
		"store/store.go": `package store
type Store struct{ base }
func (*Store) Lookup() {}
type base struct{}
func (base) Promoted() {}
func (base) Twice() {}
type Pair struct { base; other }
type other struct{}
func (other) Twice() {}
type Alias = Store
type Backend interface { reader; Put() }
type reader interface { Get() }
type Disk struct{}
func (*Disk) Get() {}
func (*Disk) Put() {}
type Aside struct{ Backend }
func (*Aside) Put() {}
type Partial struct{}
func (*Partial) Put() {}
func (*Store) Handle() {}
func Open() {}
func NewCache() *Store { return nil }
type Cache struct{}
func Load() (int, *Store) { return 0, nil }
func Names() []string { return nil }
`,
		"use/make.go": `package use
import "example.com/app/store"
func open() *store.Disk { return nil }
`,
		"use/use.go": `package use
import (
	"bytes"
	"example.com/app/go-renamed"
	"example.com/app/other"
	"example.com/app/store"
	"example.com/elsewhere/go-absent"
	core "k8s.io/api/core/v1"
)
type local struct{}
func (l *local) Lock() {}
func (l *local) Write() {}
func external(n *core.Node) { n.DeepCopy() }
func stdlib(b *bytes.Buffer) { b.Write() }
func direct(s *store.Store) { s.Lookup() }
func alias(s *store.Alias) { s.Lookup() }
func promoted(s *store.Store) { s.Promoted() }
func ambiguous(s *store.Pair) { s.Twice() }
func missing(s *store.Store) { s.Missing() }
func iface(b store.Backend) { b.Put() }
func embeddedIface(b store.Backend) { b.Get() }
func constructed() { m := other.NewEngine(); m.Start() }
func guessed() { c := store.NewCache(); c.Lookup() }
func lone(v []any) { pick(v).Only() }
func ambiguousName(v []any) { pick(v).Lookup() }
func testOnly(v []any) { pick(v).OnlyInTest() }
func unexported(v []any) { pick(v).internal() }
func function(v []any) { pick(v).Open() }
func (l *local) ownField() { l.unknown().Lock() }
type holder struct { inner; buf bytes.Buffer; backend store.Backend }
type inner struct { disk *store.Disk }
func (h *holder) field() { h.disk.Get() }
func (h *holder) externalField() { h.buf.Near() }
func (h *holder) ifaceField() { h.backend.Get() }
func (l *local) own() { l.Lock() }
func (l *local) Near() {}
func near(v []any) { pick(v).Near() }
func fromFile() { d := open(); d.Get() }
func fromPackage() { _, s := store.Load(); s.Lookup() }
func fromExternal() { b := bytes.NewReader(nil); c, _ := bytes.CutPrefix(nil, nil); b.Only(); c.Only() }
func fromUnnamed() { n := store.Names(); n.Only() }
func clause(m *renamed.Mixed) { m.Mingle() }
type Mixed struct{}
func (Mixed) Mingle() {}
func clauseUnknown(n *absent.Mixed) { n.Mingle() }
`,
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, src)
	}
	want := map[string]string{
		"external":             "",
		"stdlib":               "",
		"direct":               "store/store.go::Store.Lookup",
		"alias":                "store/store.go::Store.Lookup",
		"promoted":             "store/store.go::base.Promoted",
		"ambiguous":            "",
		"missing":              "",
		"iface":                "store/store.go::Disk.Put",
		"embeddedIface":        "store/store.go::Disk.Get",
		"constructed":          "other/other.go::Machine.Start",
		"guessed":              "store/store.go::Store.Lookup",
		"lone":                 "other/other.go::Result.Only",
		"ambiguousName":        "",
		"near":                 "use/use.go::local.Near",
		"testOnly":             "",
		"unexported":           "",
		"function":             "",
		"local.ownField":       "",
		"holder.field":         "store/store.go::Disk.Get",
		"holder.externalField": "",
		"holder.ifaceField":    "store/store.go::Disk.Get",
		"local.own":            "use/use.go::local.Lock",
		"fromFile":             "store/store.go::Disk.Get",
		"fromPackage":          "store/store.go::Store.Lookup",
		"fromExternal":         "",
		"fromUnnamed":          "",
		// A package named other than its path, and one from outside.
		"clause":        "go-renamed/r.go::Mixed.Mingle",
		"clauseUnknown": "",
	}

	store := graph.New()
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := New(store, reg, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	check := func() {
		t.Helper()
		got := map[string]string{}
		for caller := range want {
			for _, e := range store.GetOutEdges("use/use.go::" + caller) {
				// The method call, not the function that makes its receiver.
				if e.Kind == graph.EdgeCalls && (strings.Contains(e.To, "::*.") || strings.Contains(e.To[strings.LastIndex(e.To, "::")+2:], ".")) {
					got[caller] = e.To
					if graph.IsUnresolvedTarget(e.To) {
						got[caller] = ""
					}
					if caller == "iface" || caller == "embeddedIface" {
						require.Equal(t, graph.OriginASTInferred, e.Origin, caller)
						require.Equal(t, "interface", e.Meta["dispatch"], caller)
					}
				}
			}
		}
		require.Equal(t, want, got)
	}
	check()

	// Saving either side answers the same.
	for _, file := range []string{"use/use.go", "store/store.go", "other/other.go"} {
		require.NoError(t, idx.IndexFile(filepath.Join(dir, filepath.FromSlash(file))))
		check()
	}
}

// What a call through an interface, a field, a function's result or an embedded
// type means can change in a file the call does not name. After each edit, and
// after a file is deleted, every call has the target a fresh index gives it.
func TestGoMethodCallTargetsAfterEditElsewhere(t *testing.T) {
	t.Run("single file, in memory", func(t *testing.T) {
		testGoMethodCallTargetsAfterEditElsewhere(t, graph.New(), func(idx *Indexer, dir, path string) error {
			if _, err := os.Stat(path); os.IsNotExist(err) {
				idx.EvictFile(path)
				return nil
			}
			return idx.IndexFile(path)
		})
	})
	t.Run("batch, on disk", func(t *testing.T) {
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		testGoMethodCallTargetsAfterEditElsewhere(t, store, func(idx *Indexer, dir, path string) error {
			_, err := idx.IncrementalReindexPaths(dir, []string{path})
			return err
		})
	})
}

func testGoMethodCallTargetsAfterEditElsewhere(t *testing.T, live graph.Store, save func(idx *Indexer, dir, path string) error) {
	files := map[string]string{
		"go.mod":       "module example.com/app\n",
		"use/use.go":   "package use\nimport \"example.com/app/store\"\nfunc iface(b store.Backend) { b.Get() }\nfunc made() { d := store.Open(); d.Get() }\nfunc promoted(s *store.Store) { s.Promoted() }\nfunc (h *holder) field() { h.disk.Get() }\nfunc unknown(v []any) { pick(v).Promoted() }\nfunc through(o *outer) { o.Promoted() }\nfunc late(l later) { l.Late() }\n",
		"use/outer.go": "package use\nimport \"example.com/app/store\"\ntype outer struct{ store.Store }\nfunc (outer) Late() {}\n",
		"use/type.go":  "package use\nimport \"example.com/app/store\"\ntype holder struct{ disk *store.Memory }\n",
		"store/api.go": "package store\ntype Backend interface{ Get(); Put() }\nfunc Open() *Memory { return nil }\ntype Store struct{ first }\n",
		"store/mem.go": "package store\ntype Memory struct{}\nfunc (*Memory) Get() {}\nfunc (*Memory) Put() {}\ntype first struct{}\nfunc (first) Promoted() {}\n",
		"store/two.go": "package store\ntype second struct{}\nfunc (second) Promoted() {}\n",
	}
	dir := t.TempDir()
	write := func(name, src string) string {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, src)
		return path
	}
	for name, src := range files {
		write(name, src)
	}
	index := func(store graph.Store) *Indexer {
		reg := parser.NewRegistry()
		reg.Register(languages.NewGoExtractor())
		idx := New(store, reg, config.Default().Index, zap.NewNop())
		_, err := idx.Index(dir)
		require.NoError(t, err)
		return idx
	}
	targets := func(store graph.Store) map[string]string {
		got := map[string]string{}
		for _, caller := range []string{"iface", "made", "promoted", "holder.field", "unknown", "through", "late"} {
			for _, e := range store.GetOutEdges("use/use.go::" + caller) {
				if e.Kind == graph.EdgeCalls && !strings.HasSuffix(e.To, "Open") && !strings.HasSuffix(e.To, "pick") && !strings.Contains(e.To, "dep::") {
					got[caller] = strings.TrimSpace(e.To + " " + e.Origin)
					if graph.IsUnresolvedTarget(e.To) {
						got[caller] = "unresolved"
					}
				}
			}
		}
		return got
	}
	idx := index(live)
	for _, edit := range []struct {
		file, src string
		caller    string
		want      string
	}{
		// "Backend" is named like the interface, so it goes before Memory.
		{"store/disk.go", "package store\ntype backend struct{}\nfunc (*backend) Get() {}\n", "iface", "store/mem.go::Memory.Get"},
		{"store/disk.go", "package store\ntype backend struct{}\nfunc (*backend) Get() {}\nfunc (*backend) Put() {}\n", "iface", "store/disk.go::backend.Get"},
		{"store/disk.go", "package store\ntype backend struct{}\nfunc (*backend) Get() {}\n", "iface", "store/mem.go::Memory.Get"},
		{"store/api.go", "package store\ntype Backend interface{ Get(); Close() }\nfunc Open() *Memory { return nil }\ntype Store struct{ first }\n", "iface", "unresolved"},
		{"store/api.go", "package store\ntype Backend interface{ Get() }\nfunc Open() *backend { return nil }\ntype Store struct{ second }\n", "through", "store/two.go::second.Promoted"},
		{"store/api.go", files["store/api.go"], "promoted", "store/mem.go::first.Promoted"},
		{"store/api.go", "package store\ntype Backend interface{ Get(); Put() }\ntype Store struct{ first }\n", "made", "unresolved"},
		{"store/api.go", files["store/api.go"], "made", "store/mem.go::Memory.Get"},
		{"use/type.go", "package use\nimport \"example.com/app/store\"\ntype holder struct{ disk store.Backend }\n", "holder.field", "store/mem.go::Memory.Get"},
		{"use/type.go", "package use\nimport \"bytes\"\ntype holder struct{ disk bytes.Buffer }\n", "holder.field", "unresolved"},
		{"use/type.go", files["use/type.go"], "holder.field", "store/mem.go::Memory.Get"},
		// A type the call names appears, without the method, and goes.
		{"use/later.go", "package use\ntype later struct{}\n", "late", "unresolved"},
		{"use/later.go", "", "late", "use/outer.go::outer.Late"},
		// Files deleted: with the picked implementation, with one of two
		// methods a name can mean, with a field's type, with a result's.
		{"store/disk.go", "package store\ntype backend struct{}\nfunc (*backend) Get() {}\nfunc (*backend) Put() {}\n", "iface", "store/disk.go::backend.Get"},
		{"store/disk.go", "", "iface", "store/mem.go::Memory.Get"},
		{"store/two.go", "", "unknown", "store/mem.go::first.Promoted"},
		{"use/type.go", "", "holder.field", "store/mem.go::Memory.Get"},
		{"use/type.go", files["use/type.go"], "holder.field", "store/mem.go::Memory.Get"},
		{"store/api.go", "", "promoted", "unresolved"},
		{"store/mem.go", "", "made", "unresolved"},
	} {
		path := write(edit.file, edit.src)
		if edit.src == "" {
			require.NoError(t, os.Remove(path))
		}
		require.NoError(t, save(idx, dir, path))
		got := targets(live)
		fresh := graph.New()
		index(fresh)
		require.Equal(t, targets(fresh), got, edit.file+": "+edit.src)
		require.Equal(t, edit.want, strings.Fields(got[edit.caller])[0], edit.file+": "+edit.src)
	}
}
