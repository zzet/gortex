package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
)

// maxSkillSymbols caps how many graph symbols the generated SKILL.md
// lists in its "Key symbols" map (and how many ride on the JSON
// response). The most-referenced symbols are the useful ones; the long
// tail lives in the reference files.
const maxSkillSymbols = 40

// skillSymbol is one graph-derived symbol surfaced in a generated
// skill: a load-bearing definition under the bundled directory, ranked
// by inbound references.
type skillSymbol struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Signature string `json:"signature,omitempty"`
	RelPath   string `json:"rel_path"`
	Line      int    `json:"line"`
	FanIn     int    `json:"fan_in"`
}

// registerGenerateSkillTool wires generate_skill — emits a
// `.claude/skills/<name>/SKILL.md` plus a `references/` tree from a
// directory of source files. First MCP-native skill generator;
// mirrors repomix's generateSkillTool.ts surface so existing
// agent workflows that pack-and-ship a directory as a skill have a
// drop-in primitive.
func (s *Server) registerGenerateSkillTool() {
	s.addTool(
		mcp.NewTool("generate_skill",
			mcp.WithDescription("Bundle a directory into a Claude Code skill. Walks `directory`, applies include/ignore patterns, and writes `<output_dir>/SKILL.md` plus `<output_dir>/references/<relpath>` for each kept file. The SKILL.md is graph-aware: beyond the reference index it carries a \"Key symbols\" map — the region's most-referenced functions/types/methods (by inbound references from the Gortex graph) with their signatures and locations — so the skill points an agent at the area's API surface, not just a file listing. Use to ship a region of the codebase as a model-invoked skill."),
			mcp.WithString("directory", mcp.Description("Directory to bundle (repo-relative or absolute).")),
			mcp.WithString("skill_name", mcp.Description("Skill name (kebab-case). Defaults to the directory's basename.")),
			mcp.WithString("description", mcp.Description("Description for the skill picker. Defaults to a templated 'Use when working with <name>'.")),
			mcp.WithString("output_dir", mcp.Description("Where to write SKILL.md (repo-relative or absolute). Defaults to .claude/skills/<skill_name>/ under the resolved input directory's repo root. Agent sessions cannot write under .claude/skills: their default is the staging folder .gortex/generated-skills/<skill_name>/, and the result's next_step / move_command tell the user how to review and install it.")),
			mcp.WithString("include_patterns", mcp.Description("Comma-separated glob patterns (filepath.Match syntax) for files to KEEP. Matched against the file path RELATIVE to `directory`. Empty = keep all.")),
			mcp.WithString("ignore_patterns", mcp.Description("Comma-separated glob patterns for files to SKIP. Applied after include_patterns. Empty = no extra exclusion. The common noise (.git/, node_modules/, .gortex/, .claude/) is always skipped.")),
			mcp.WithBoolean("compress", mcp.Description("When true, reference files written for Go / TS / JS / Python source get function bodies elided via the same compress_bodies surface as read_file. Default false.")),
			mcp.WithNumber("max_references", mcp.Description("Cap on the number of files written under references/ (default: 50).")),
			mcp.WithBoolean("dry_run", mcp.Description("When true, returns what WOULD be written without touching disk. Default false.")),
			mcp.WithString("format", mcp.Description("Output format: json (default), gcx, or toon")),
		),
		s.handleGenerateSkill,
	)
}

// generateSkillResult captures one file the tool placed under
// references/. Returned in the response so callers can pipe the list
// into a follow-up commit or sanity-check.
type generateSkillRef struct {
	RelPath      string `json:"rel_path"`
	BytesWritten int    `json:"bytes_written"`
	Compressed   bool   `json:"compressed,omitempty"`
}

func (s *Server) handleGenerateSkill(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	rawDir, err := req.RequireString("directory")
	if err != nil {
		return mcp.NewToolResultError("directory is required"), nil
	}

	absDir, _, err := s.resolveFilePath(ctx, rawDir)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("resolve directory: %v", err)), nil
	}
	info, err := os.Stat(absDir)
	if err != nil || !info.IsDir() {
		return mcp.NewToolResultError(fmt.Sprintf("%s is not a directory", rawDir)), nil
	}

	skillName := strings.TrimSpace(req.GetString("skill_name", ""))
	if skillName == "" {
		skillName = sluggify(filepath.Base(absDir))
	}
	if skillName == "" {
		return mcp.NewToolResultError("skill_name could not be derived from directory; pass it explicitly"), nil
	}
	// skill_name becomes a path component of the default output directory, so
	// it has to BE a single component. Refuse rather than sanitise: silently
	// writing a differently-named skill than the caller asked for is worse
	// than an error they can act on.
	if err := validateSkillNameComponent(skillName); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	description := strings.TrimSpace(req.GetString("description", ""))
	// A blank description is filled in after the walk so it can quote
	// the graph-derived symbol/file counts.
	descAuto := description == ""

	includes := splitCSV(req.GetString("include_patterns", ""))
	ignores := splitCSV(req.GetString("ignore_patterns", ""))
	compress := req.GetBool("compress", false)
	maxRefs := max(req.GetInt("max_references", 50), 1)
	dryRun := req.GetBool("dry_run", false)

	// output_dir defaults to a directory under the resolved input
	// directory's repo root that the request's skill delivery picks:
	// .claude/skills/<skill_name>/ for the operator, a staging folder for an
	// agent session (see skillDeliveryFor). The caller can override with a
	// repo-relative or absolute path.
	outputDir := strings.TrimSpace(req.GetString("output_dir", ""))
	var absOutputDir, repoRoot string
	var delivery skillDelivery
	if outputDir == "" {
		repoRoot = repoRootContaining(absDir)
		if repoRoot == "" {
			repoRoot = absDir
		}
		delivery = s.skillDeliveryFor(ctx)
		absOutputDir = delivery.defaultOutputDir(repoRoot, skillName)
		// Confine the default destination on the same terms as an explicit
		// output_dir. validateSkillNameComponent already keeps the name from
		// walking up; this is the structural backstop that does not depend on
		// it — it also catches a .claude/skills symlinked out of the root, and
		// it keeps the invariant if the name rules ever loosen.
		if gerr := s.guardSymlinkWithinRepo(ctx, absOutputDir); gerr != nil {
			return mcp.NewToolResultError(gerr.Error()), nil
		}
	} else {
		// Confine the override: resolveFilePath refuses any path outside
		// every indexed repo root, so an absolute output_dir can no longer
		// escape into the home dir / system paths (SECURITY.md confinement
		// invariant). Refuse rather than fall back to the literal path.
		resolved, _, rerr := s.resolveFilePath(ctx, outputDir)
		if rerr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("resolve output_dir: %v", rerr)), nil
		}
		absOutputDir = resolved
	}
	if gerr := guardGitMetadataMutation(ctx, absOutputDir); gerr != nil {
		return mcp.NewToolResultError(gerr.Error()), nil
	}
	if delivery != nil && !dryRun {
		if err := delivery.prepare(ctx, s, repoRoot, absOutputDir); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}
	// The references/ tree and SKILL.md are written below the checked
	// directory; a symlinked references/ (or a deeper link) would carry those
	// writes elsewhere, so each target is checked again before it is written.
	if !dryRun {
		if gerr := s.guardAgentOutputFile(ctx, filepath.Join(absOutputDir, "references")); gerr != nil {
			return mcp.NewToolResultError(gerr.Error()), nil
		}
	}

	// Walk the directory once, collecting candidates that pass
	// every filter. The walk also enforces the cap so the work
	// is bounded even on huge trees.
	refs := []generateSkillRef{}
	skipped := 0
	walkErr := filepath.WalkDir(absDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, _ := filepath.Rel(absDir, path)
		if rel == "." {
			return nil
		}
		base := filepath.Base(path)
		// Hard-coded noise filter — same set the indexer skips by
		// default. We don't want bundled skills to ship vendor trees.
		if isAlwaysSkipped(base) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}

		if !matchAny(includes, rel) {
			skipped++
			return nil
		}
		if matchesIgnore(ignores, rel) {
			skipped++
			return nil
		}
		if len(refs) >= maxRefs {
			skipped++
			return nil
		}
		// A link whose target leaves the indexed repositories is not copied
		// into the bundle; links that stay inside are followed as before.
		if d.Type()&os.ModeSymlink != 0 && s.guardSymlinkWithinRepo(ctx, path) != nil {
			skipped++
			return nil
		}

		body, readErr := readRegularFile(path)
		if readErr != nil {
			skipped++
			return nil
		}
		compressedHere := false
		if compress && shouldCompressByExt(base) {
			// Lightweight body elision — language-aware compression
			// lives in internal/elide, but it requires a parser
			// pipeline we don't want to spin up here. The body-line
			// elision below removes the inner content of every
			// brace-balanced block while keeping signatures and
			// comments. Conservative and language-agnostic enough
			// for a skill reference dump.
			body = []byte(elideBraceBodies(string(body)))
			compressedHere = true
		}
		refs = append(refs, generateSkillRef{
			RelPath:      rel,
			BytesWritten: len(body),
			Compressed:   compressedHere,
		})

		if dryRun {
			return nil
		}
		destPath := filepath.Join(absOutputDir, "references", rel)
		if err := s.guardAgentOutputFile(ctx, destPath); err != nil {
			return err
		}
		if err := s.writeOutputFile(ctx, destPath, body); err != nil {
			return fmt.Errorf("write %s: %w", destPath, err)
		}
		return nil
	})
	if walkErr != nil {
		return mcp.NewToolResultError(fmt.Sprintf("walk %s: %v", absDir, walkErr)), nil
	}

	// Graph payload: turn the flat file dump into a symbol map. The
	// most-referenced symbols under the bundled directory (with their
	// signatures) tell the agent what the region's API surface is —
	// far more useful than a bare list of file paths.
	symbols := s.collectSkillSymbols(ctx, absDir, refs)
	if descAuto {
		description = defaultSkillDescription(skillName, rawDir, len(refs), len(symbols))
	}

	skillBody := buildSkillMarkdown(skillName, description, refs, symbols)
	skillPath := filepath.Join(absOutputDir, "SKILL.md")

	if !dryRun {
		if err := s.guardAgentOutputFile(ctx, skillPath); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if err := s.writeOutputFile(ctx, skillPath, []byte(skillBody)); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("write SKILL.md: %v", err)), nil
		}
	}

	sort.Slice(refs, func(i, j int) bool { return refs[i].RelPath < refs[j].RelPath })

	result := map[string]any{
		"skill_name":      skillName,
		"description":     description,
		"skill_path":      skillPath,
		"output_dir":      absOutputDir,
		"reference_count": len(refs),
		"references":      refs,
		"symbol_count":    len(symbols),
		"symbols":         topSkillSymbols(symbols, maxSkillSymbols),
		"skipped":         skipped,
		"dry_run":         dryRun,
		"compressed":      compress,
	}
	if delivery != nil {
		delivery.annotate(result, repoRoot, skillName, absOutputDir, dryRun)
	}
	return s.respondJSONOrTOON(ctx, req, result)
}

// buildSkillMarkdown produces the SKILL.md body with YAML
// frontmatter plus a sorted reference index. Format mirrors what
// the claudecode adapter emits for its bundled skills so Claude Code
// picks the file up without configuration.
func buildSkillMarkdown(name, description string, refs []generateSkillRef, symbols []skillSymbol) string {
	var b strings.Builder
	b.WriteString("---\n")
	// Both scalars are quoted and escaped: validateSkillNameComponent already
	// keeps the name to a safe charset, but the frontmatter must be
	// well-formed on its own terms rather than by trusting an upstream check.
	b.WriteString("name: \"" + escapeYAMLDoubleQuoted(name) + "\"\n")
	b.WriteString("description: \"" + escapeYAMLDoubleQuoted(description) + "\"\n")
	b.WriteString("---\n\n")
	b.WriteString("# " + name + "\n\n")
	b.WriteString(description + "\n\n")

	// Graph-derived symbol map: the load-bearing symbols (ranked by how
	// many places reference them) with signatures and locations, so the
	// skill points the agent at the region's API surface rather than a
	// bare file listing.
	if top := topSkillSymbols(symbols, maxSkillSymbols); len(top) > 0 {
		b.WriteString("## Key symbols\n\n")
		b.WriteString("Most-referenced symbols in this area (by inbound references), from the Gortex graph:\n\n")
		for _, sym := range top {
			fmt.Fprintf(&b, "- `%s` (%s)", sym.Name, sym.Kind)
			if sym.Signature != "" {
				fmt.Fprintf(&b, " — `%s`", collapseWhitespace(sym.Signature))
			}
			fmt.Fprintf(&b, " — `%s:%d`", sym.RelPath, sym.Line)
			if sym.FanIn > 0 {
				fmt.Fprintf(&b, " (%d refs)", sym.FanIn)
			}
			b.WriteString("\n")
		}
		if len(symbols) > len(top) {
			fmt.Fprintf(&b, "\n_+%d more symbols across the reference files below._\n", len(symbols)-len(top))
		}
		b.WriteString("\n")
	}

	b.WriteString("## References\n\n")
	if len(refs) == 0 {
		b.WriteString("(no reference files included — none matched the include/ignore patterns)\n")
		return b.String()
	}
	sorted := append([]generateSkillRef(nil), refs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].RelPath < sorted[j].RelPath })
	for _, r := range sorted {
		fmt.Fprintf(&b, "- `references/%s` (%d bytes)", r.RelPath, r.BytesWritten)
		if r.Compressed {
			b.WriteString(" — bodies compressed")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// collectSkillSymbols pulls the symbol nodes the Gortex graph holds for
// the bundled files and ranks them by inbound references (fan-in), so a
// generated skill leads with the region's most load-bearing API. It is
// best-effort: a region the daemon hasn't indexed yields no symbols and
// the skill falls back to its plain reference list.
func (s *Server) collectSkillSymbols(ctx context.Context, absDir string, refs []generateSkillRef) []skillSymbol {
	g := s.readerFor(ctx)
	if g == nil {
		return nil
	}
	var ids []string
	nodeByID := map[string]*graph.Node{}
	relByID := map[string]string{}
	for _, r := range refs {
		fp := s.repoRelative(filepath.Join(absDir, r.RelPath))
		for _, n := range g.GetFileNodes(fp) {
			if n == nil || !isSkillSymbolKind(n.Kind) {
				continue
			}
			if _, dup := nodeByID[n.ID]; dup {
				continue
			}
			nodeByID[n.ID] = n
			relByID[n.ID] = r.RelPath
			ids = append(ids, n.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}

	fan := make(map[string]int, len(ids))
	for id, edges := range g.GetInEdgesByNodeIDs(ids) {
		fan[id] = len(edges)
	}

	syms := make([]skillSymbol, 0, len(ids))
	for _, id := range ids {
		n := nodeByID[id]
		sig, _ := n.Meta["signature"].(string)
		syms = append(syms, skillSymbol{
			Name:      n.Name,
			Kind:      string(n.Kind),
			Signature: sig,
			RelPath:   relByID[id],
			Line:      n.StartLine,
			FanIn:     fan[id],
		})
	}
	sort.Slice(syms, func(i, j int) bool {
		if syms[i].FanIn != syms[j].FanIn {
			return syms[i].FanIn > syms[j].FanIn // most-referenced first
		}
		if syms[i].RelPath != syms[j].RelPath {
			return syms[i].RelPath < syms[j].RelPath
		}
		return syms[i].Line < syms[j].Line
	})
	return syms
}

// isSkillSymbolKind keeps the definition kinds worth surfacing in a
// skill's symbol map and drops the noise (params, locals, imports,
// fields, file/package nodes).
func isSkillSymbolKind(k graph.NodeKind) bool {
	switch string(k) {
	case "function", "method", "type", "interface", "constant", "variable":
		return true
	default:
		return false
	}
}

// topSkillSymbols returns the first limit symbols (already sorted by
// fan-in), or all of them when fewer.
func topSkillSymbols(syms []skillSymbol, limit int) []skillSymbol {
	if len(syms) <= limit {
		return syms
	}
	return syms[:limit]
}

// defaultSkillDescription builds the auto description, quoting the
// graph-derived symbol/file counts when any symbols were found.
func defaultSkillDescription(name, rawDir string, fileCount, symbolCount int) string {
	if symbolCount > 0 {
		return fmt.Sprintf("Use when working with %s (%d symbols across %d files). Bundled from %s.", name, symbolCount, fileCount, rawDir)
	}
	return fmt.Sprintf("Use when working with %s. Bundled from %s.", name, rawDir)
}

// collapseWhitespace flattens a multi-line signature to a single line
// so it renders cleanly in a markdown list item.
func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// escapeYAMLDoubleQuoted escapes the double-quoted YAML string form
// — backslash and double-quote are the only sequences we have to
// handle for descriptions that come from user input.
func escapeYAMLDoubleQuoted(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	// Line breaks and tabs become escape sequences rather than riding into
	// the file literally. A raw newline parses today only because a
	// double-quoted scalar folds across lines; keeping the scalar on one
	// physical line means the frontmatter does not depend on that folding
	// behaviour being identical in every YAML reader that loads the skill.
	s = strings.ReplaceAll(s, "\r", `\r`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, "\t", `\t`)
	return s
}

// sluggify converts a directory basename to a stable kebab-case
// skill name. Non-alphanumeric runs collapse to a single dash; the
// result is lowercased and trimmed.
func sluggify(in string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(in) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// validateSkillNameComponent refuses a skill_name that is not a single, safe
// path component.
//
// skill_name is joined into the default output directory
// (<repo-root>/.claude/skills/<name>), so a separator, a "..", an absolute
// path or a Windows volume name relocates everything the tool writes — the
// SKILL.md and the whole references/ tree — outside the indexed repository
// root. GHSA-w42c-h7hr-f67p closed the explicit output_dir arm by routing it
// through resolveFilePath; the default arm never went through that choke
// point, so the same escape survived here.
//
// SKILL.md is agent-instruction content, and Gortex installs its own curated
// skills at ~/.claude/skills/gortex-*/SKILL.md, so an escape does not just
// litter the filesystem: it plants (or overwrites) instructions that load
// into every later agent session.
func validateSkillNameComponent(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("skill_name is empty")
	case strings.ContainsAny(name, `/\`):
		return fmt.Errorf("skill_name %q must be a single path component: path separators are not allowed", name)
	case filepath.IsAbs(name), filepath.VolumeName(name) != "":
		return fmt.Errorf("skill_name %q must be a single path component, not a path", name)
	case name == ".", name == "..", filepath.Clean(name) != name:
		return fmt.Errorf("skill_name %q must be a single path component, not a directory traversal", name)
	}
	// The name is also emitted as the YAML `name:` key and used as an
	// on-disk directory name, so restrict it to the kebab-case charset the
	// tool documents. Without this a newline in the name injects further
	// frontmatter keys — `allowed-tools:` among them — into the generated
	// SKILL.md, and the response payload then reports a skill_name that the
	// file on disk does not declare. Deliberately ASCII: skill names are
	// ecosystem identifiers, and every default derived here comes from
	// sluggify, which already emits [a-z0-9-] only.
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return fmt.Errorf("skill_name %q may only contain letters, digits, '-', '_' and '.' (got %q)", name, r)
		}
	}
	// The skill directory is meant to move between machines, so names
	// Windows cannot create (device names, with or without an extension) or
	// silently alters (a trailing dot) are refused everywhere.
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return fmt.Errorf("skill_name %q may not end in '.' or a space", name)
	}
	if isWindowsReservedName(name) {
		return fmt.Errorf("skill_name %q is a name Windows reserves for a device", name)
	}
	return nil
}

// isWindowsReservedName reports CON, PRN, AUX, NUL, COM1-9 and LPT1-9, in any
// case, with or without an extension.
func isWindowsReservedName(name string) bool {
	stem, _, _ := strings.Cut(strings.ToUpper(name), ".")
	switch stem {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) {
		return stem[3] >= '1' && stem[3] <= '9'
	}
	return false
}

// isAlwaysSkipped lists the directory bases that are noise in every
// project — vendor trees, VCS, build caches, our own metadata.
func isAlwaysSkipped(base string) bool {
	switch base {
	case ".git", ".hg", ".svn",
		"node_modules", "vendor",
		".venv", "venv", "__pycache__",
		".gortex", ".claude",
		"dist", "build", "target":
		return true
	}
	return false
}

// shouldCompressByExt reports whether elideBraceBodies is meaningful
// for this extension — purely brace-bound languages benefit; YAML /
// JSON / markdown should be passed through unchanged.
func shouldCompressByExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".java", ".kt", ".rs", ".c", ".cpp", ".cc", ".h", ".hpp", ".cs":
		return true
	}
	return false
}

// elideBraceBodies replaces the body of every brace-balanced block
// at the top level with `{ /* N lines elided */ }`. Conservative:
// only collapses blocks deeper than one line, never touches strings
// or comments. Good enough for skill reference dumps where the goal
// is to give the agent a skeleton.
func elideBraceBodies(src string) string {
	var out strings.Builder
	depth := 0
	bodyStart := -1
	bodyStartLine := 0
	lineNo := 1
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch c {
		case '\n':
			lineNo++
			if depth == 0 {
				out.WriteByte(c)
			}
		case '{':
			if depth == 0 {
				out.WriteByte(c)
				bodyStart = i
				bodyStartLine = lineNo
			}
			depth++
		case '}':
			depth--
			if depth == 0 && bodyStart >= 0 {
				lines := lineNo - bodyStartLine
				if lines > 1 {
					fmt.Fprintf(&out, " /* %d lines elided */ ", lines)
				} else {
					// Single-line body — keep verbatim.
					out.WriteString(src[bodyStart+1 : i])
				}
				out.WriteByte(c)
				bodyStart = -1
			}
		default:
			if depth == 0 {
				out.WriteByte(c)
			}
		}
	}
	return out.String()
}

// matchAny returns true when patterns is empty (no filter) or any
// pattern matches rel. filepath.Match handles the "*", "?", "["
// metacharacters; deeper double-star support is intentionally
// omitted — repomix's surface uses the same convention.
func matchAny(patterns []string, rel string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		if p == "" {
			continue
		}
		if matchPathPattern(p, rel) {
			return true
		}
	}
	return false
}

// matchesIgnore returns true when any ignore pattern matches rel.
func matchesIgnore(patterns []string, rel string) bool {
	for _, p := range patterns {
		if p == "" {
			continue
		}
		if matchPathPattern(p, rel) {
			return true
		}
	}
	return false
}

// matchPathPattern matches a glob against either the full relative
// path or the basename. The dual-test lets a caller write `*.go`
// without prefixing it with `**/`.
func matchPathPattern(pattern, rel string) bool {
	if ok, _ := filepath.Match(pattern, rel); ok {
		return true
	}
	if ok, _ := filepath.Match(pattern, filepath.Base(rel)); ok {
		return true
	}
	// Directory-prefix shortcut: pattern ending in "/*" or just a
	// directory name should match anything inside it.
	if strings.HasSuffix(pattern, "/*") {
		prefix := strings.TrimSuffix(pattern, "/*")
		if strings.HasPrefix(rel, prefix+"/") || rel == prefix {
			return true
		}
	}
	if strings.HasPrefix(rel, pattern+"/") {
		return true
	}
	return false
}
