package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A package's __init__ module records its from-import bindings on its file
// node, so the resolver can follow `from pkg import name` to the definition:
// relative ones by file-path stem (a parent-level `..other` included),
// absolute ones by dotted module, and a star import under "*". Submodule
// imports (`from . import util`, `from .. import y`) and other modules record
// nothing.
func TestPyExtractor_InitRecordsReexports(t *testing.T) {
	src := []byte(`from .impl import get
from .impl import load as fetch
from pkg.other import run, stop as halt
from . import util
from .impl import *
from ..other import x
from .. import y
`)
	e := NewPythonExtractor()
	result, err := e.Extract("pkg/sub/__init__.py", src)
	require.NoError(t, err)
	require.NotEmpty(t, result.Nodes)
	file := result.Nodes[0]
	require.Equal(t, graph.KindFile, file.Kind)
	assert.Equal(t, map[string]any{
		"get":   "./pkg/sub/impl#get",
		"fetch": "./pkg/sub/impl#load",
		"run":   "pkg.other#run",
		"halt":  "pkg.other#stop",
		"x":     "./pkg/other#x",
		"*":     "./pkg/sub/impl#*",
	}, file.Meta[graph.PyReexportsMeta])

	result, err = e.Extract("pkg/sub/mod.py", src)
	require.NoError(t, err)
	assert.Nil(t, result.Nodes[0].Meta[graph.PyReexportsMeta])
}
