package indexer

import (
	"context"
	"maps"
	"slices"
	"sort"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestBuildCommitLayerStructuralImplements(t *testing.T) {
	const (
		goMod = "module example.com/fixture\n\ngo 1.22\n"
		disk  = `package store

type Disk struct{}

func (d *Disk) Read(key string) string { return key }
`
		reader = `package api

type Reader interface {
	Read(key string) string
}
`
		sameFolderReader = `package store

type Reader interface {
	Read(key string) string
}
`
		readerWithExtra = `package api

type Reader interface {
	Read(key string) string
	Write(key, val string) error
}
`
		readerReferencingDisk = `package api

import "example.com/fixture/store"

type Reader interface {
	Read(key string) string
}

func Use(d *store.Disk) string { return d.Read("k") }
`
		unrelatedCloser = `package other

type Logger struct{}

func (l *Logger) Close() error { return nil }
`
		multiMethodIface = `package api

type ReadCloser interface {
	Read(key string) string
	Close() error
}
`
	)

	cases := []struct {
		name           string
		base           map[string]string
		target         map[string]string
		wantImplements []string
		wantAbsent     []string
		notInClosure   []string
	}{
		{
			name: "adds interface in another package",
			base: map[string]string{
				"go.mod":        goMod,
				"store/disk.go": disk,
			},
			target: map[string]string{
				"go.mod":        goMod,
				"store/disk.go": disk,
				"api/reader.go": reader,
			},
			wantImplements: []string{"repo/store/disk.go::Disk -> repo/api/reader.go::Reader"},
		},
		{
			name: "adds interface in same folder as type",
			base: map[string]string{
				"go.mod":        goMod,
				"store/disk.go": disk,
			},
			target: map[string]string{
				"go.mod":          goMod,
				"store/disk.go":   disk,
				"store/reader.go": sameFolderReader,
			},
			wantImplements: []string{"repo/store/disk.go::Disk -> repo/store/reader.go::Reader"},
		},
		{
			name: "removes method from existing interface so type now satisfies it",
			base: map[string]string{
				"go.mod":        goMod,
				"store/disk.go": disk,
				"api/reader.go": readerWithExtra,
			},
			target: map[string]string{
				"go.mod":        goMod,
				"store/disk.go": disk,
				"api/reader.go": reader,
			},
			wantImplements: []string{"repo/store/disk.go::Disk -> repo/api/reader.go::Reader"},
		},
		{
			name: "adds interface in file that also uses the type",
			base: map[string]string{
				"go.mod":        goMod,
				"store/disk.go": disk,
			},
			target: map[string]string{
				"go.mod":        goMod,
				"store/disk.go": disk,
				"api/reader.go": readerReferencingDisk,
			},
			wantImplements: []string{"repo/store/disk.go::Disk -> repo/api/reader.go::Reader"},
		},
		{
			name: "adds type that satisfies existing interface",
			base: map[string]string{
				"go.mod":        goMod,
				"api/reader.go": reader,
			},
			target: map[string]string{
				"go.mod":        goMod,
				"api/reader.go": reader,
				"store/disk.go": disk,
			},
			wantImplements: []string{"repo/store/disk.go::Disk -> repo/api/reader.go::Reader"},
		},
		{
			name: "adds method to interface so type loses implements edge",
			base: map[string]string{
				"go.mod":        goMod,
				"store/disk.go": disk,
				"api/reader.go": reader,
			},
			target: map[string]string{
				"go.mod":        goMod,
				"store/disk.go": disk,
				"api/reader.go": readerWithExtra,
			},
			wantAbsent: []string{"repo/store/disk.go::Disk -> repo/api/reader.go::Reader"},
		},
		{
			name: "common method name does not pull in partial match",
			base: map[string]string{
				"go.mod":          goMod,
				"store/disk.go":   disk,
				"other/logger.go": unrelatedCloser,
			},
			target: map[string]string{
				"go.mod":            goMod,
				"store/disk.go":     disk,
				"other/logger.go":   unrelatedCloser,
				"api/readcloser.go": multiMethodIface,
			},
			notInClosure: []string{"repo/other/logger.go"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := builderTempDir(t, "repo")
			builderWriteTree(t, repoDir, tc.base)
			builderGit(t, repoDir, "init")
			builderGit(t, repoDir, "config", "user.email", "test@example.com")
			builderGit(t, repoDir, "config", "user.name", "Test")
			builderGit(t, repoDir, "add", "-A")
			builderGit(t, repoDir, "commit", "-m", "base")
			baseTree := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")

			store := builderOpenStore(t, "base")
			builderIndex(t, store, repoDir)

			targetDir := builderTempDir(t, "target")
			builderWriteTree(t, targetDir, tc.target)

			targetTree := func() string {
				builderWriteTree(t, repoDir, tc.target)
				builderGit(t, repoDir, "add", "-A")
				builderGit(t, repoDir, "commit", "-m", "target")
				return builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")
			}()

			genID, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
				Identity: GenerationIdentity{
					OwnerKind:  "dedicated_graph",
					GraphID:    "graph-impl",
					LayerID:    "layer-" + targetTree,
					CheckoutID: "checkout-impl",
				},
				Base:          store,
				RepoDir:       repoDir,
				BaseTreeOID:   baseTree,
				TargetTreeOID: targetTree,
				RootPath:      repoDir,
				RepoPrefix:    builderRepoPrefix,
				WorkspaceID:   builderRepoPrefix,
				ProjectID:     builderRepoPrefix,
			})
			if err != nil {
				t.Fatalf("BuildCommitLayer: %v", err)
			}

			for _, path := range tc.notInClosure {
				if slices.Contains(report.ClosurePaths, path) {
					t.Fatalf("closure %v unexpectedly included %s", report.ClosurePaths, path)
				}
			}

			flat := builderOpenStore(t, "flat")
			builderIndex(t, flat, targetDir)

			composed := builderComposed(t, store, genID)
			gotEdges := collectImplementsPairs(composed)
			wantEdges := collectImplementsPairs(flat)

			if !maps.Equal(gotEdges, wantEdges) {
				t.Fatalf("implements mismatch:\n  composed: %v\n  flat:     %v\n  closure:  %v",
					sortedImplKeys(gotEdges), sortedImplKeys(wantEdges), report.ClosurePaths)
			}
			for _, pair := range tc.wantImplements {
				if _, ok := gotEdges[pair]; !ok {
					t.Fatalf("missing expected implements edge %s (got %v)", pair, sortedImplKeys(gotEdges))
				}
			}
			for _, pair := range tc.wantAbsent {
				if _, ok := gotEdges[pair]; ok {
					t.Fatalf("unexpected implements edge %s still present", pair)
				}
			}
		})
	}
}

func collectImplementsPairs(r graph.Reader) map[string]struct{} {
	out := make(map[string]struct{})
	for e := range r.EdgesByKind(graph.EdgeImplements) {
		if e == nil {
			continue
		}
		out[e.From+" -> "+e.To] = struct{}{}
	}
	return out
}

func sortedImplKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
