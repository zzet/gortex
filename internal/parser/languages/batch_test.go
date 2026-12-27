package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestBatchExtractor_Basics(t *testing.T) {
	src := []byte(`@echo off
call helpers.bat
goto start

:start
echo starting
call :setup
goto done

:setup
echo setting up
goto :eof

:done
echo done
`)
	e := NewBatchExtractor()
	require.Equal(t, "batch", e.Language())

	res, err := e.Extract("run.bat", src)
	require.NoError(t, err)

	var gotStart, gotSetup, gotDone bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "start":
			gotStart = true
		case "setup":
			gotSetup = true
		case "done":
			gotDone = true
		}
	}
	var gotImport, gotCallEdge bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::helpers.bat" {
			gotImport = true
		}
		if ed.Kind == graph.EdgeCalls && ed.To == "unresolved::setup" {
			gotCallEdge = true
		}
	}
	assert.True(t, gotStart)
	assert.True(t, gotSetup)
	assert.True(t, gotDone)
	assert.True(t, gotImport)
	assert.True(t, gotCallEdge)
}

func TestBatchExtractor_EmptyInput(t *testing.T) {
	res, err := NewBatchExtractor().Extract("e.bat", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestBatchExtractor_JumpsBehindOtherCommands(t *testing.T) {
	src := []byte(`@echo off
if "%1"=="" goto usage

:build all targets
if errorlevel 1 goto Fail
if exist "C:\a (b)\x" (call :clean) else call :Pack "%1"
for %%f in (a b) do call :one %%f
call "%~dp0tools\env.bat" x64 && goto pack
@call helpers.cmd
echo goto usage & call:one
rem goto usage
set next=goto usage
:FAIL
:clean
:pack
:one
:usage
`)
	res, err := NewBatchExtractor().Extract("run.bat", src)
	require.NoError(t, err)

	lines := map[string]int{}
	for _, n := range res.Nodes {
		if n.Kind == graph.KindFunction {
			lines[n.Name] = n.StartLine
		}
	}
	assert.Equal(t, map[string]int{"build": 4, "FAIL": 13, "clean": 14, "pack": 15, "one": 16, "usage": 17}, lines)

	type link struct {
		to   string
		line int
	}
	var calls, imports []link
	for _, ed := range res.Edges {
		switch ed.Kind {
		case graph.EdgeCalls:
			assert.Equal(t, "run.bat::build", ed.From)
			calls = append(calls, link{ed.To, ed.Line})
		case graph.EdgeImports:
			imports = append(imports, link{ed.To, ed.Line})
		}
	}
	assert.Equal(t, []link{
		{"unresolved::FAIL", 5},
		{"unresolved::clean", 6},
		{"unresolved::pack", 6},
		{"unresolved::one", 7},
		{"unresolved::pack", 8},
		{"unresolved::one", 10},
	}, calls)
	assert.Equal(t, []link{
		{`unresolved::import::tools\env.bat`, 8},
		{"unresolved::import::helpers.cmd", 9},
	}, imports)
}

func TestBatchExtractor_JumpsBehindConditions(t *testing.T) {
	for _, tc := range []struct {
		line string
		want []string
	}{
		{`if exist set.txt goto done`, []string{"done"}},
		{`if not exist echo.log call :done`, []string{"done"}},
		{`if defined title goto done`, []string{"done"}},
		{`if errorlevel 1 goto done`, []string{"done"}},
		{`if exist a.txt set next=goto done`, nil},
		{`if exist a.txt echo(goto done`, nil},
		{`if "%1"=="x" (goto one) else(goto done)`, []string{"one", "done"}},
		{`for %%f in (a b) do(call :done)`, []string{"done"}},
	} {
		src := []byte(":start\n" + tc.line + "\n:one\n:done\n")
		res, err := NewBatchExtractor().Extract("run.bat", src)
		require.NoError(t, err)
		var got []string
		for _, ed := range res.Edges {
			if ed.Kind == graph.EdgeCalls {
				got = append(got, ed.To[len("unresolved::"):])
			}
		}
		assert.Equal(t, tc.want, got, tc.line)
	}
}
