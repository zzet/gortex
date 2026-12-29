package languages

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// CMake is command-call-structured. `function(NAME ...)` /
// `macro(NAME ...)` introduce callable blocks terminated by
// `endfunction()` / `endmacro()`; `add_library` / `add_executable`
// declare build targets (modelled as function nodes); `set(NAME ...)`
// declares variables; `include(...)` and `add_subdirectory(...)`
// are imports. Any other command is a call of a function or a macro,
// unless it is one of CMake's own.
//
// The indentation is matched with [ \t], not \s: \s also takes the line breaks
// of blank lines before a declaration, which would move its start line up.
var (
	cmakeFunctionRe      = regexp.MustCompile(`(?mi)^[ \t]*function\s*\(\s*([A-Za-z_][\w-]*)`)
	cmakeMacroRe         = regexp.MustCompile(`(?mi)^[ \t]*macro\s*\(\s*([A-Za-z_][\w-]*)`)
	cmakeIncludeRe       = regexp.MustCompile(`(?mi)^[ \t]*include\s*\(\s*([^)\s]+)`)
	cmakeAddSubdirRe     = regexp.MustCompile(`(?mi)^[ \t]*add_subdirectory\s*\(\s*([^)\s]+)`)
	cmakeSetRe           = regexp.MustCompile(`(?mi)^[ \t]*set\s*\(\s*([A-Za-z_][\w]*)`)
	cmakeSetOutsideRe    = regexp.MustCompile(`^[^()]*\b(?:PARENT_SCOPE|CACHE)\b`)
	cmakeAddLibraryRe    = regexp.MustCompile(`(?mi)^[ \t]*add_library\s*\(\s*([A-Za-z_][\w.+:-]*)`)
	cmakeAddExecutableRe = regexp.MustCompile(`(?mi)^[ \t]*add_executable\s*\(\s*([A-Za-z_][\w.+:-]*)`)
)

// CMakeExtractor extracts CMake source using regex.
type CMakeExtractor struct{}

func NewCMakeExtractor() *CMakeExtractor { return &CMakeExtractor{} }

func (e *CMakeExtractor) Language() string     { return "cmake" }
func (e *CMakeExtractor) Extensions() []string { return []string{".cmake", "CMakeLists.txt"} }

func (e *CMakeExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	src, code := blankCMakeText(src)
	lines := strings.Split(string(code), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "cmake",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, kind graph.NodeKind, start, end int) {
		if name == "" {
			return
		}
		id := filePath + "::" + name
		if seen[id] {
			return
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name,
			FilePath: filePath, StartLine: start, EndLine: end,
			Language: "cmake",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	// find returns the matches that are not in the text of a string.
	find := func(re *regexp.Regexp) [][]int {
		var found [][]int
		for _, m := range re.FindAllSubmatchIndex(src, -1) {
			if strings.HasSuffix(strings.TrimRight(string(code[m[0]:m[2]]), " \t\r\n"), "(") {
				found = append(found, m)
			}
		}
		return found
	}
	// Command names are not case-sensitive, so calls link to the declared name.
	declared := make(map[string]string)
	var scopes []funcRange // functions have variables of their own, macros do not

	for _, m := range find(cmakeFunctionRe) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		end := findKeywordBlockEnd(lines, line, "endfunction")
		declared[strings.ToLower(name)] = name
		scopes = append(scopes, funcRange{id: name, startLine: line, endLine: end})
		add(name, graph.KindFunction, line, end)
	}
	for _, m := range find(cmakeMacroRe) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		declared[strings.ToLower(name)] = name
		add(name, graph.KindFunction, line, findKeywordBlockEnd(lines, line, "endmacro"))
	}
	for _, m := range find(cmakeAddLibraryRe) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindFunction, line, line)
	}
	for _, m := range find(cmakeAddExecutableRe) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindFunction, line, line)
	}
	for _, m := range find(cmakeSetRe) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		if findEnclosingFunc(scopes, line) != "" && !cmakeSetOutsideRe.Match(code[m[1]:]) {
			continue // a local variable of the function
		}
		add(name, graph.KindVariable, line, line)
	}

	for _, m := range find(cmakeIncludeRe) {
		mod := strings.Trim(string(src[m[2]:m[3]]), `"`)
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}
	for _, m := range find(cmakeAddSubdirRe) {
		mod := strings.Trim(string(src[m[2]:m[3]]), `"`)
		line := lineAt(src, m[0])
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + mod,
			Kind: graph.EdgeImports, FilePath: filePath, Line: line,
		})
	}

	funcRanges := buildFuncRanges(result)
	lineStarts := lineStartOffsets(code)
	for _, m := range cmakeCommands(code) {
		name := string(code[m[0]:m[1]])
		lower := strings.ToLower(name)
		if cmakeBuiltins[lower] {
			continue
		}
		if known, ok := declared[lower]; ok {
			name = known
		}
		line := lineForOffset(lineStarts, m[0])
		callerID := findEnclosingFunc(funcRanges, line)
		if callerID == "" {
			callerID = fileNode.ID // most calls stand outside a function
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: callerID, To: "unresolved::" + name,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
		})
	}

	return result, nil
}

// cmakeCommands returns the position of every command name: a word before an
// opening parenthesis that is not itself in the arguments of a command. What
// stands behind another character, as in `my-func(`, is no name.
func cmakeCommands(code []byte) [][2]int {
	var found [][2]int
	depth, start, end := 0, -1, -1
	broken := false
	for i, c := range code {
		switch {
		case c == '(':
			if depth == 0 && start >= 0 {
				found = append(found, [2]int{start, end})
			}
			depth++
			start = -1
		case c == ')':
			depth = max(0, depth-1)
			start = -1
		case c == '\n' || c == '\r':
			start, broken = -1, false
		case depth > 0 || broken || c == ' ' || c == '\t':
		case c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9':
			if start < 0 || end != i {
				start = i
			}
			end = i + 1
		case c < 0x80: // not a byte order mark
			start, broken = -1, true
		}
	}
	return found
}

// blankCMakeText returns the source without its comments, and the same without
// the text of quoted and bracket arguments. The blanked bytes become spaces, so
// that offsets and line numbers stay as they are.
func blankCMakeText(src []byte) (text, code []byte) {
	text, code = bytes.Clone(src), bytes.Clone(src)
	blank := func(out []byte, from, to int) {
		for i := from; i < to; i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	// bracketEnd returns the end of `[[ ... ]]` or `[=[ ... ]=]`, or -1.
	bracketEnd := func(open int) int {
		i := open + 1
		for i < len(src) && src[i] == '=' {
			i++
		}
		if open >= len(src) || src[open] != '[' || i >= len(src) || src[i] != '[' {
			return -1
		}
		closing := "]" + strings.Repeat("=", i-open-1) + "]"
		n := bytes.Index(src[i+1:], []byte(closing))
		if n < 0 {
			return len(src)
		}
		return i + 1 + n + len(closing)
	}
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '\\':
			blank(code, i, min(i+2, len(src))) // an escaped character, such as \(
			i++
		case '#':
			end := bracketEnd(i + 1)
			if end < 0 {
				end = i
				for end < len(src) && src[end] != '\n' {
					end++
				}
			}
			blank(text, i, end)
			blank(code, i, end)
			i = end - 1
		case '[':
			if i > 0 && strings.IndexByte(" \t\r\n(", src[i-1]) < 0 {
				continue
			}
			if end := bracketEnd(i); end > 0 {
				blank(code, i, end)
				i = end - 1
			}
		case '"':
			end := i + 1
			for end < len(src) && src[end] != '"' {
				if src[end] == '\\' {
					end++
				}
				end++
			}
			end = min(end, len(src))
			blank(code, i+1, end)
			i = end
		}
	}
	return text, code
}

// cmakeBuiltins holds the commands of CMake itself, in lower case.
var cmakeBuiltins = func() map[string]bool {
	set := make(map[string]bool)
	for _, name := range strings.Fields(`
		add_compile_definitions add_compile_options add_custom_command
		add_custom_target add_definitions add_dependencies add_executable
		add_library add_link_options add_subdirectory add_test aux_source_directory
		block break build_command build_name cmake_diagnostic cmake_file_api
		cmake_host_system_information cmake_instrumentation cmake_language
		cmake_minimum_required cmake_parse_arguments cmake_path cmake_pkg_config
		cmake_policy configure_file continue create_test_sourcelist ctest_build
		ctest_configure ctest_coverage ctest_empty_binary_directory ctest_memcheck
		ctest_read_custom_files ctest_run_script ctest_sleep ctest_start
		ctest_submit ctest_test ctest_update ctest_upload define_property
		discover_tests else elseif enable_language enable_testing endblock
		endforeach endfunction endif endmacro endwhile exec_program execute_process
		export export_library_dependencies file find_file find_library find_package
		find_path find_program fltk_wrap_ui foreach function get_cmake_property
		get_directory_property get_filename_component get_property
		get_source_file_property get_target_property get_test_property if include
		include_directories include_external_msproject include_guard
		include_regular_expression install install_files install_programs
		install_targets link_directories link_libraries list load_cache load_command
		macro make_directory mark_as_advanced math message option
		output_required_files project qt_wrap_cpp qt_wrap_ui remove
		remove_definitions return separate_arguments set set_directory_properties
		set_property set_source_files_properties set_target_properties
		set_tests_properties site_name source_group string subdir_depends subdirs
		target_compile_definitions target_compile_features target_compile_options
		target_include_directories target_link_directories target_link_libraries
		target_link_options target_precompile_headers target_sources try_compile
		try_run unset use_mangled_mesa utility_source variable_requires
		variable_watch while write_file
	`) {
		set[name] = true
	}
	return set
}()

var _ parser.Extractor = (*CMakeExtractor)(nil)
