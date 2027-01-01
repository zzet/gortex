package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestCMakeExtractor_Basics(t *testing.T) {
	src := []byte(`cmake_minimum_required(VERSION 3.20)
project(demo)

include(utils.cmake)
add_subdirectory(src)

set(SOURCES main.cpp util.cpp)

function(greet NAME)
  message(STATUS "hello ${NAME}")
endfunction()

macro(log_msg MSG)
  message(STATUS ${MSG})
endmacro()

add_library(mylib STATIC ${SOURCES})
add_executable(app main.cpp)
`)
	e := NewCMakeExtractor()
	require.Equal(t, "cmake", e.Language())

	res, err := e.Extract("CMakeLists.txt", src)
	require.NoError(t, err)

	var gotGreet, gotLog, gotLib, gotExe, gotSources bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "greet":
			gotGreet = true
		case "log_msg":
			gotLog = true
		case "mylib":
			gotLib = true
		case "app":
			gotExe = true
		case "SOURCES":
			gotSources = true
		}
	}
	var gotInclude bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::utils.cmake" {
			gotInclude = true
		}
	}
	assert.True(t, gotGreet)
	assert.True(t, gotLog)
	assert.True(t, gotLib)
	assert.True(t, gotExe)
	assert.True(t, gotSources)
	assert.True(t, gotInclude)
}

func TestCMakeExtractor_EmptyInput(t *testing.T) {
	res, err := NewCMakeExtractor().Extract("CMakeLists.txt", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestCMakeExtractor_Calls(t *testing.T) {
	src := []byte(`include("cmake/tools.cmake")

function(Add_Tool name)
  # helper(x)
  set(local_name "${name}
function(ghost)")
  set(result 1 PARENT_SCOPE)
  if((NOT WIN32) AND (name))
    _tool_flags(${name}) # other(x)
  endif()
  target_link_libraries(${name} PRIVATE core)
ENDFUNCTION()

macro(_tool_flags name)
  set(TOOL_FLAGS "-Wall")
  message(STATUS "flags (${name}) call(x)")
endmacro()

#[[
include(ghost.cmake)
add_library(ghost a.c)
]]
add_library(core.base a.c)
add_library(Core::base ALIAS core.base)
add_tool(app)
FetchContent_Declare(fmt URL [=[ call(x) ]=])
`)
	res, err := NewCMakeExtractor().Extract("CMakeLists.txt", src)
	require.NoError(t, err)

	got := map[string][2]int{}
	for _, n := range res.Nodes[1:] {
		got[n.Name] = [2]int{n.StartLine, n.EndLine}
	}
	assert.Equal(t, map[string][2]int{
		"Add_Tool":    {3, 12},
		"result":      {7, 7},
		"_tool_flags": {14, 17},
		"TOOL_FLAGS":  {15, 15},
		"core.base":   {23, 23},
		"Core::base":  {24, 24},
	}, got)

	type link struct {
		from, to string
		line     int
	}
	var links []link
	for _, ed := range res.Edges {
		if ed.Kind != graph.EdgeDefines {
			links = append(links, link{ed.From, ed.To, ed.Line})
		}
	}
	assert.Equal(t, []link{
		{"CMakeLists.txt", "unresolved::import::cmake/tools.cmake", 1},
		{"CMakeLists.txt::Add_Tool", "unresolved::_tool_flags", 9},
		{"CMakeLists.txt", "unresolved::Add_Tool", 25},
		{"CMakeLists.txt", "unresolved::FetchContent_Declare", 26},
	}, links)
}

func TestCMakeExtractor_EscapedParentheses(t *testing.T) {
	src := []byte(`function(read_all)
  string(REGEX REPLACE \(.* "" out ${in})
  string(REGEX REPLACE a\) word (b) out ${in})
  my-func(x)
  read_next(out)
endfunction()
`)
	res, err := NewCMakeExtractor().Extract("read.cmake", src)
	require.NoError(t, err)
	var calls []string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeCalls {
			calls = append(calls, ed.To)
		}
	}
	assert.Equal(t, []string{"unresolved::read_next"}, calls)
}
