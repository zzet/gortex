//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// TestIndexKeepsDeclaredImplementationsInEveryLanguage indexes real source
// with every extractor registered and pins where "implements" comes from.
//
// The method-set guess is off for C#, PHP, Rust, VB.NET, Kotlin, Dart and
// Objective-C, whose extractors emit the declared relationship themselves; a
// type there that merely shares a method name implements nothing. Java and Swift record a
// declared conformance only as a reference, so for them the guess is still the
// source of "implements" and must keep producing it: turning it off for every
// language that implements by declaration left find_implementations empty for
// Java and Swift interfaces. Go matches by shape and is the control.
//
// Kotlin, Dart and Objective-C record no interface method list, so before they
// emitted the declared edge they had no "implements" edge at all (#1760).
func TestIndexKeepsDeclaredImplementationsInEveryLanguage(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"java/Runner.java": "public interface Runner { void run(); }\n",
		"java/Worker.java": "public class Worker implements Runner { public void run() {} }\n",
		"swift/Shapes.swift": "protocol Drawable { func draw() }\n" +
			"class Pen: Drawable { func draw() {} }\n",
		"csharp/Run.cs": "public interface IRun { void Go(); }\n" +
			"public class Impl : IRun { public void Go() {} }\n" +
			"public class Lookalike { public void Go() {} }\n",
		"vb/Run.vb": "Public Interface IRunVb\n    Sub Go()\nEnd Interface\n\n" +
			"Public Class ImplVb\n    Implements IRunVb\n    Public Sub Go() Implements IRunVb.Go\n    End Sub\nEnd Class\n\n" +
			"Public Class LookalikeVb\n    Public Sub Go()\n    End Sub\nEnd Class\n",
		"php/Run.php": "<?php\ninterface IRunPhp { public function go(); }\n" +
			"class ImplPhp implements IRunPhp { public function go() {} }\n" +
			"class LookalikePhp { public function go() {} }\n",
		"rust/src/lib.rs": "pub trait Runs { fn go(&self); }\n" +
			"pub struct ImplRs;\nimpl Runs for ImplRs { fn go(&self) {} }\n" +
			"pub struct LookalikeRs;\nimpl LookalikeRs { pub fn go(&self) {} }\n",
		"golang/run.go": "package run\n\ntype Runner interface{ Run() }\n\n" +
			"type Worker struct{}\n\nfunc (Worker) Run() {}\n",
		"kotlin/Engine.kt": "interface Starter { fun start() }\n" +
			"class Engine : Starter { override fun start() {} }\n" +
			"class LookalikeKt { fun start() {} }\n" +
			"class KtWorker : Runner { override fun run() {} }\n",
		"dart/engine.dart": "abstract class StarterDart { void start(); }\n" +
			"class EngineDart implements StarterDart { void start() {} }\n" +
			"class LookalikeDart { void start() {} }\n",
		"objc/Engine.m": "@protocol StarterObjC\n- (void)start;\n@end\n\n" +
			"@interface EngineObjC : NSObject <StarterObjC>\n@end\n\n" +
			"@interface LookalikeObjC : NSObject\n- (void)start;\n@end\n\n" +
			"@interface ObjCPen : NSObject <Drawable>\n@end\n",
	}
	for rel, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, content)
	}

	g := graph.New()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Workers = 2
	_, err := New(g, reg, cfg, zap.NewNop()).Index(dir)
	require.NoError(t, err)

	byName := map[string]*graph.Node{}
	for _, n := range g.AllNodes() {
		if n.Kind == graph.KindType || n.Kind == graph.KindInterface {
			byName[n.Language+":"+n.Name] = n
		}
	}
	implements := func(t *testing.T, typ, iface string) bool {
		t.Helper()
		from, to := byName[typ], byName[iface]
		require.NotNil(t, from, "no type node %s", typ)
		require.NotNil(t, to, "no interface node %s", iface)
		for _, e := range g.GetOutEdges(from.ID) {
			if e.Kind == graph.EdgeImplements && e.To == to.ID {
				return true
			}
		}
		return false
	}

	for _, c := range []struct{ typ, iface string }{
		{"java:Worker", "java:Runner"},
		{"swift:Pen", "swift:Drawable"},
		{"csharp:Impl", "csharp:IRun"},
		{"vbnet:ImplVb", "vbnet:IRunVb"},
		{"php:ImplPhp", "php:IRunPhp"},
		{"rust:ImplRs", "rust:Runs"},
		{"go:Worker", "go:Runner"},
		{"kotlin:Engine", "kotlin:Starter"},
		{"dart:EngineDart", "dart:StarterDart"},
		{"objc:EngineObjC", "objc:StarterObjC"},
		// The declared edge crosses languages of one runtime: the guess no
		// longer runs for Kotlin or Objective-C types, so it must.
		{"kotlin:KtWorker", "java:Runner"},
		{"objc:ObjCPen", "swift:Drawable"},
	} {
		require.True(t, implements(t, c.typ, c.iface), "%s must implement %s", c.typ, c.iface)
	}
	for _, c := range []struct{ typ, iface string }{
		{"csharp:Lookalike", "csharp:IRun"},
		{"vbnet:LookalikeVb", "vbnet:IRunVb"},
		{"php:LookalikePhp", "php:IRunPhp"},
		{"rust:LookalikeRs", "rust:Runs"},
		{"kotlin:LookalikeKt", "kotlin:Starter"},
		{"dart:LookalikeDart", "dart:StarterDart"},
		{"objc:LookalikeObjC", "objc:StarterObjC"},
	} {
		require.False(t, implements(t, c.typ, c.iface), "%s declares nothing; sharing a method name is not implementing %s", c.typ, c.iface)
	}
}
