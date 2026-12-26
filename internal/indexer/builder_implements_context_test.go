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

	t.Run("interface_in_same_folder", func(t *testing.T) {
		sameIface := "package store\n\ntype Reader interface {\n\tRead(key string) string\n}\n"
		treeA := map[string]string{
			"go.mod":          goMod,
			"store/reader.go": sameIface,
		}
		treeB := map[string]string{
			"go.mod":          goMod,
			"store/reader.go": sameIface,
			"store/disk.go":   diskGo,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})

	t.Run("interface_loses_method_existing_type_satisfies", func(t *testing.T) {
		treeA := map[string]string{
			"go.mod":        goMod,
			"store/disk.go": diskGo,
			"api/reader.go": readV2,
		}
		treeB := map[string]string{
			"go.mod":        goMod,
			"store/disk.go": diskGo,
			"api/reader.go": readGo,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})

	t.Run("interface_file_uses_type", func(t *testing.T) {
		apiUse := "package api\n\nimport \"example.com/repro/store\"\n\ntype Reader interface {\n\tRead(key string) string\n}\n\nfunc Use(d *store.Disk) string { return d.Read(\"k\") }\n"
		treeA := map[string]string{
			"go.mod":        goMod,
			"store/disk.go": diskGo,
		}
		treeB := map[string]string{
			"go.mod":        goMod,
			"store/disk.go": diskGo,
			"api/reader.go": apiUse,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})

	t.Run("type_embeds_method_provider", func(t *testing.T) {
		baseGo := "package store\n\ntype Base struct{}\n\nfunc (b *Base) Read(key string) string { return key }\n"
		wrapGo := "package store\n\ntype Wrap struct {\n\t*Base\n}\n"
		treeA := map[string]string{
			"go.mod":        goMod,
			"api/reader.go": readGo,
			"store/base.go": baseGo,
		}
		treeB := map[string]string{
			"go.mod":        goMod,
			"api/reader.go": readGo,
			"store/base.go": baseGo,
			"store/wrap.go": wrapGo,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})

	t.Run("sibling_split_add_type_and_method", func(t *testing.T) {
		typeOnly := "package store\n\ntype Disk struct{}\n"
		methodOnly := "package store\n\nfunc (d *Disk) Read(key string) string { return key }\n"
		treeA := map[string]string{
			"go.mod":        goMod,
			"api/reader.go": readGo,
		}
		treeB := map[string]string{
			"go.mod":             goMod,
			"api/reader.go":      readGo,
			"store/disk.go":      typeOnly,
			"store/disk_read.go": methodOnly,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})

	t.Run("sibling_add_method_existing_type", func(t *testing.T) {
		typeOnly := "package store\n\ntype Disk struct{}\n"
		methodOnly := "package store\n\nfunc (d *Disk) Read(key string) string { return key }\n"
		treeA := map[string]string{
			"go.mod":        goMod,
			"api/reader.go": readGo,
			"store/disk.go": typeOnly,
		}
		treeB := map[string]string{
			"go.mod":             goMod,
			"api/reader.go":      readGo,
			"store/disk.go":      typeOnly,
			"store/disk_read.go": methodOnly,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})

	t.Run("sibling_remove_method_existing_type", func(t *testing.T) {
		typeOnly := "package store\n\ntype Disk struct{}\n"
		methodOnly := "package store\n\nfunc (d *Disk) Read(key string) string { return key }\n"
		treeA := map[string]string{
			"go.mod":             goMod,
			"api/reader.go":      readGo,
			"store/disk.go":      typeOnly,
			"store/disk_read.go": methodOnly,
		}
		treeB := map[string]string{
			"go.mod":        goMod,
			"api/reader.go": readGo,
			"store/disk.go": typeOnly,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
	})

	t.Run("body_only_edit_adds_no_closure_files", func(t *testing.T) {
		diskV2 := "package store\n\ntype Disk struct{}\n\nfunc (d *Disk) Read(key string) string { return \"v2:\" + key }\n"
		// Add an interface Disk does NOT implement so the only way other.go could
		// enter the closure is if the new walk falsely treated Disk as moved.
		otherGo := "package other\n\ntype Writer interface {\n\tWrite(key string) error\n}\n"
		treeA := map[string]string{
			"go.mod":         goMod,
			"api/reader.go":  readGo,
			"other/other.go": otherGo,
			"store/disk.go":  diskGo,
		}
		treeB := map[string]string{
			"go.mod":         goMod,
			"api/reader.go":  readGo,
			"other/other.go": otherGo,
			"store/disk.go":  diskV2,
		}
		c := buildClosureCase(t, treeA, treeB)
		builderAssertReadersAgree(t, c.composed, c.flat)
		for _, p := range c.report.ClosureDeclaredPaths {
			if p == "other/other.go" {
				t.Fatalf("body-only edit unexpectedly pulled unrelated interface file %q into declared closure: %v", p, c.report.ClosureDeclaredPaths)
			}
		}
		// Verify directly that the new walk skips an unchanged type's method set
		// without building the interface posting (existing EdgeImplements handles api/reader.go).
		for _, p := range c.report.ClosureDependentPaths {
			t.Fatalf("body-only edit unexpectedly added dependent file %q: %v", p, c.report.ClosureDependentPaths)
		}
	})
}
