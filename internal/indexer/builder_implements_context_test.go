//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"testing"
)

// TestBuildCommitLayer_ImplementsAcrossPackages verifies that a commit layer
// emits the same method-set `implements` edges as a fresh flat index when a
// commit adds only one side of a type/interface pair (#3223).
func TestBuildCommitLayer_ImplementsAcrossPackages(t *testing.T) {
	const (
		goMod  = "module example.com/repro\n\ngo 1.22\n"
		diskGo = "package store\n\ntype Disk struct{}\n\nfunc (d *Disk) Read(key string) string { return key }\n"
		readGo = "package api\n\ntype Reader interface {\n\tRead(key string) string\n}\n"
		readV2 = "package api\n\ntype Reader interface {\n\tRead(key string) string\n\tClose() error\n}\n"
	)

	t.Run("type_then_interface", func(t *testing.T) {
		treeA := map[string]string{
			"go.mod":        goMod,
			"store/disk.go": diskGo,
		}
		treeB := map[string]string{
			"go.mod":        goMod,
			"store/disk.go": diskGo,
			"api/reader.go": readGo,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})

	t.Run("interface_then_type", func(t *testing.T) {
		treeA := map[string]string{
			"go.mod":        goMod,
			"api/reader.go": readGo,
		}
		treeB := map[string]string{
			"go.mod":        goMod,
			"api/reader.go": readGo,
			"store/disk.go": diskGo,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})

	t.Run("interface_gains_unsatisfied_method", func(t *testing.T) {
		treeA := map[string]string{
			"go.mod":        goMod,
			"store/disk.go": diskGo,
			"api/reader.go": readGo,
		}
		treeB := map[string]string{
			"go.mod":        goMod,
			"store/disk.go": diskGo,
			"api/reader.go": readV2,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})

	t.Run("interface_removed", func(t *testing.T) {
		treeA := map[string]string{
			"go.mod":        goMod,
			"store/disk.go": diskGo,
			"api/reader.go": readGo,
		}
		treeB := map[string]string{
			"go.mod":        goMod,
			"store/disk.go": diskGo,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})
}
