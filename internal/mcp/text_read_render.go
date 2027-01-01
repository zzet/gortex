package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graphpath"
	"github.com/zzet/gortex/internal/graphview"
)

// antigravityTextMaxBytes keeps default agent-facing payloads (read_file and
// search_text text, and the default budget of a facade reply) inline below Antigravity CLI's
// ~10 KB transport spill cutoff, leaving ~1 KB of headroom for view/freshness
// riders and wrapper overhead.
const antigravityTextMaxBytes = 9_000

// maxSearchTextRowBytes caps any single oversized match row (for example a
// minified bundle line) when a multi-match search_text payload exceeds its
// display budget, so one long line at row >= 1 cannot hide subsequent matches.
const maxSearchTextRowBytes = 512

const (
	readFileETagPlaceholder   = "0000000000000000"
	readFileReadAtPlaceholder = "2006-01-02T15:04:05.999999999+00:00"
)

func isAntigravityClient(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	return matchesClientAlias(n, "antigravity") || matchesClientAlias(n, "antigravity-client")
}

func isLineTextAgentClient(name string) bool {
	if isKnownAgentClient(name) || isAntigravityClient(name) {
		return true
	}
	n := strings.ToLower(strings.TrimSpace(name))
	return matchesClientAlias(n, "codex-mcp-client")
}

// useTextReadFormat reports whether read_file or search_text should render the
// line-addressable plain-text view instead of JSON/TOON. Explicit format
// arguments always win; omitted or whitespace-only format defaults to text for
// coding-agent sessions while preserving JSON for unknown/CLI/HTTP callers.
func (s *Server) useTextReadFormat(ctx context.Context, req mcp.CallToolRequest) bool {
	if raw, ok := req.GetArguments()["format"].(string); ok {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			return strings.EqualFold(trimmed, "text")
		}
	}
	if s == nil {
		return false
	}
	sess := s.sessionFor(ctx)
	if sess == nil {
		return false
	}
	return isLineTextAgentClient(sess.snapshotClientName())
}

// explicitTextFormatOverride reports whether the caller pinned format="text" on
// a session that does not default to text, so continuation hints preserve it.
func (s *Server) explicitTextFormatOverride(ctx context.Context, req mcp.CallToolRequest) bool {
	raw, ok := req.GetArguments()["format"].(string)
	if !ok || !strings.EqualFold(strings.TrimSpace(raw), "text") {
		return false
	}
	if s == nil {
		return true
	}
	sess := s.sessionFor(ctx)
	return sess == nil || !isLineTextAgentClient(sess.snapshotClientName())
}

func (s *Server) defaultTextReadBudget(ctx context.Context) int {
	if s.isAntigravitySession(ctx) {
		return antigravityTextMaxBytes
	}
	return defaultMaxBytes
}

// isAntigravitySession reports whether the request's session is Antigravity CLI.
func (s *Server) isAntigravitySession(ctx context.Context) bool {
	if s == nil {
		return false
	}
	sess := s.sessionFor(ctx)
	return sess != nil && isAntigravityClient(sess.snapshotClientName())
}

// withClientDefaultBudget gives a forwarded facade call that sets no byte or
// token budget the Antigravity default, so its reply is fitted inline rather
// than spilled to a file by the client. The handlers and the freshness
// reservation all read it from the request; withExplicitBudget runs first, so
// the call still counts as a default-budget call. Other clients are unchanged.
func (s *Server) withClientDefaultBudget(ctx context.Context, req mcp.CallToolRequest) mcp.CallToolRequest {
	if src, _ := resolveBudgetSource(req); src != budgetSourceDefault || !s.isAntigravitySession(ctx) {
		return req
	}
	return withMaxBytes(req, antigravityTextMaxBytes)
}

// cloneToolArguments gives read handlers a private map for rewriting arguments.
func cloneToolArguments(req mcp.CallToolRequest) map[string]any {
	return maps.Clone(req.GetArguments())
}

// withMaxBytes returns req with max_bytes set to n on a copy of its arguments,
// so the caller's map is never mutated.
func withMaxBytes(req mcp.CallToolRequest, n int) mcp.CallToolRequest {
	args := cloneToolArguments(req)
	if args == nil {
		args = make(map[string]any)
	}
	args["max_bytes"] = n
	req.Params.Arguments, req.Params.RawArguments = args, nil
	return req
}

func (s *Server) effectiveToolBudget(ctx context.Context, toolName string, req mcp.CallToolRequest) int {
	if (toolName == "read_file" || toolName == "search_text") && s.useTextReadFormat(ctx, req) {
		if src, _ := resolveBudgetSource(req); src == budgetSourceDefault {
			return s.defaultTextReadBudget(ctx)
		}
	}
	return effectiveBudget(req)
}

func displayBudgetForNotice(ctx context.Context, budget int) int {
	if tb, reserved := ctx.Value(toolFreshnessBudgetKey{}).(toolFreshnessBudget); reserved && tb.cap > 0 {
		return tb.cap
	}
	return budget
}

// viewRiderReserveBytes estimates the inline bytes attachViewRider will prepend
// for a routed text read/search response, including a 64-byte safety margin for
// a late base_changed fallback downgrade and any checkoutRouteBehind rider line.
func viewRiderReserveBytes(ctx context.Context) int {
	view := requestViewFromContext(ctx)
	if view == nil || view.rider == nil {
		return 0
	}
	fields := viewRiderFields(view)
	reserve := 0
	if line := formatViewRiderLine(fields); line != "" {
		reserve += len(line) + 1 + 64
	}
	if view.checkoutRouteBehind {
		if behindLine := freshnessLineText(fields); behindLine != "" {
			reserve += len(behindLine) + 1
		}
	}
	return reserve
}

func sanitizeSingleLine(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

// formatViewRiderLine renders a compact, deterministic single-line view
// provenance header from viewRiderFields(view), guarding optional fields that
// routeless freshness carriers omit.
func formatViewRiderLine(fields map[string]any) string {
	if len(fields) == 0 {
		return ""
	}
	parts := make([]string, 0, 10)
	if v, ok := fields["requested_view"].(string); ok && v != "" {
		parts = append(parts, "requested="+sanitizeSingleLine(v))
	}
	if v, ok := fields["actual_view"].(string); ok && v != "" {
		parts = append(parts, "actual="+sanitizeSingleLine(v))
	}
	if v, ok := fields["exact"].(bool); ok {
		parts = append(parts, fmt.Sprintf("exact=%t", v))
	}
	if v, ok := fields["fallback_reason"].(string); ok && v != "" {
		parts = append(parts, "fallback_reason="+sanitizeSingleLine(v))
	}
	if v, ok := fields["resolved_ref"].(string); ok && v != "" {
		parts = append(parts, "resolved_ref="+sanitizeSingleLine(v))
	}
	if v, ok := fields["resolved_commit"].(string); ok && v != "" {
		parts = append(parts, "resolved_commit="+sanitizeSingleLine(shortFreshSHA(v)))
	}
	if v := freshnessGraphState(fields); v != "" {
		parts = append(parts, "graph_freshness="+sanitizeSingleLine(v))
	}
	if v, ok := fields["fresh"].(bool); ok {
		parts = append(parts, fmt.Sprintf("fresh=%t", v))
	}
	if v, ok := fields["fresh_reason"].(string); ok && v != "" {
		parts = append(parts, "fresh_reason="+sanitizeSingleLine(v))
	}
	if v, ok := fields["base_changed"].(bool); ok && v {
		parts = append(parts, "base_changed=true")
	}
	if len(parts) == 0 {
		return ""
	}
	return "view: " + strings.Join(parts, " ")
}

func explicitRequestViewSelector(ctx context.Context) graphview.Selector {
	view := requestViewFromContext(ctx)
	if view == nil || view.selectedAutomatically {
		return graphview.Selector{}
	}
	sel := view.requestedSelector
	if sel.Kind == "" || sel.Kind == graphview.SelectorAuto {
		return graphview.Selector{}
	}
	if sel.Kind == graphview.SelectorCommit && view.rider != nil && strings.HasPrefix(view.rider.ResolvedCommit, sel.Value) {
		// A continuation names the commit that answered, not its abbreviation.
		sel.Value = view.rider.ResolvedCommit
	}
	return sel
}

func formatViewSelectorArg(sel graphview.Selector) string {
	if sel.Kind == "" || sel.Kind == graphview.SelectorAuto {
		return ""
	}
	parts := make([]string, 0, 5)
	parts = append(parts, "kind:"+strconv.Quote(string(sel.Kind)))
	if sel.GraphID != "" {
		parts = append(parts, "graph_id:"+strconv.Quote(sel.GraphID))
	}
	if sel.CheckoutID != "" {
		parts = append(parts, "checkout_id:"+strconv.Quote(sel.CheckoutID))
	}
	if sel.Path != "" {
		parts = append(parts, "path:"+strconv.Quote(sel.Path))
	}
	if sel.Value != "" {
		parts = append(parts, "value:"+strconv.Quote(sel.Value))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

type readFileCallOptions struct {
	facade         bool
	path           string
	offset         int
	limit          int
	disableBudget  bool
	allowSecrets   bool
	explicitText   bool
	compressBodies bool
	keepSpec       string
	maxLines       int
	maxChars       int
	fidelityGlobs  string
	viewSelector   graphview.Selector
}

func formatReadFileCall(opts readFileCallOptions) string {
	viewArg := formatViewSelectorArg(opts.viewSelector)
	if opts.facade {
		args := []string{
			`operation:"file"`,
			fmt.Sprintf("target:{file:%s}", strconv.Quote(opts.path)),
		}
		var callOpts []string
		if opts.offset > 0 {
			callOpts = append(callOpts, fmt.Sprintf("offset:%d", opts.offset))
		}
		if opts.limit > 0 {
			callOpts = append(callOpts, fmt.Sprintf("limit:%d", opts.limit))
		}
		if opts.compressBodies {
			callOpts = append(callOpts, "compress_bodies:true")
		}
		if opts.keepSpec != "" {
			callOpts = append(callOpts, fmt.Sprintf("keep:%s", strconv.Quote(opts.keepSpec)))
		}
		if opts.maxLines > 0 {
			callOpts = append(callOpts, fmt.Sprintf("max_lines:%d", opts.maxLines))
		}
		if opts.maxChars > 0 {
			callOpts = append(callOpts, fmt.Sprintf("max_chars:%d", opts.maxChars))
		}
		if opts.fidelityGlobs != "" {
			callOpts = append(callOpts, fmt.Sprintf("fidelity_globs:%s", strconv.Quote(opts.fidelityGlobs)))
		}
		if opts.allowSecrets {
			callOpts = append(callOpts, "allow_secrets:true")
		}
		if len(callOpts) > 0 {
			args = append(args, "options:{"+strings.Join(callOpts, ", ")+"}")
		}
		var out []string
		if opts.explicitText {
			out = append(out, `format:"text"`)
		}
		if opts.disableBudget {
			out = append(out, "max_bytes:0")
		}
		if len(out) > 0 {
			args = append(args, "output:{"+strings.Join(out, ", ")+"}")
		}
		if viewArg != "" {
			args = append(args, "view:"+viewArg)
		}
		return "read(" + strings.Join(args, ", ") + ")"
	}
	args := []string{fmt.Sprintf("path:%s", strconv.Quote(opts.path))}
	if opts.offset > 0 {
		args = append(args, fmt.Sprintf("offset:%d", opts.offset))
	}
	if opts.limit > 0 {
		args = append(args, fmt.Sprintf("limit:%d", opts.limit))
	}
	if opts.compressBodies {
		args = append(args, "compress_bodies:true")
	}
	if opts.keepSpec != "" {
		args = append(args, fmt.Sprintf("keep:%s", strconv.Quote(opts.keepSpec)))
	}
	if opts.maxLines > 0 {
		args = append(args, fmt.Sprintf("max_lines:%d", opts.maxLines))
	}
	if opts.maxChars > 0 {
		args = append(args, fmt.Sprintf("max_chars:%d", opts.maxChars))
	}
	if opts.fidelityGlobs != "" {
		args = append(args, fmt.Sprintf("fidelity_globs:%s", strconv.Quote(opts.fidelityGlobs)))
	}
	if opts.explicitText {
		args = append(args, `format:"text"`)
	}
	if opts.disableBudget {
		args = append(args, "max_bytes:0")
	}
	if opts.allowSecrets {
		args = append(args, "allow_secrets:true")
	}
	if viewArg != "" {
		args = append(args, "view:"+viewArg)
	}
	return "read_file(" + strings.Join(args, ", ") + ")"
}

func countSourceLines(content []byte, hasTrailingNewline bool) int {
	if len(content) == 0 {
		return 0
	}
	n := bytes.Count(content, []byte("\n")) + 1
	if hasTrailingNewline && content[len(content)-1] == '\n' {
		n--
	}
	return n
}

type readFileTextPhysicalMeta struct {
	requested           bool
	resolvedPath        string
	byteCount           int
	contentSHA256       string
	contentSource       string
	sameBufferAsContent bool
	symlinkResolved     bool
	readAt              string
}

type readFileTextHeaderSpec struct {
	relPath                 string
	startLine               int
	endLine                 int
	totalLines              int
	pastEOF                 bool
	windowed                bool
	budgetWindowed          bool
	singleLineTruncated     bool
	budgetTruncated         bool
	binary                  bool
	maxCharsTruncated       bool
	compressed              bool
	compressedShownLines    int
	compressedRenderedLines int
	bytesShown              int
	originalBytes           int
	language                string
	etag                    string
	servedFrom              string
	viewURI                 string
	dependentsHeader        string
	compressionPending      bool
	sourceEvidence          map[string]any
	physical                readFileTextPhysicalMeta
	truncatedLine           int
	truncatedLineShown      int
	truncatedLineOrig       int
	displayBudget           int
	omissions               []map[string]any
	retrieveFullLine        string
	retrieveFull            string
	nextCall                string
}

func formatReadFileTextHeader(h readFileTextHeaderSpec) string {
	var b strings.Builder
	b.Grow(320)
	b.WriteString("path: ")
	b.WriteString(sanitizeSingleLine(h.relPath))
	b.WriteByte('\n')

	b.WriteString("lines: ")
	switch {
	case h.binary && h.budgetTruncated:
		b.WriteString("0-0/0 (binary, partial)")
	case h.binary:
		b.WriteString("0-0/0 (binary)")
	case h.pastEOF:
		fmt.Fprintf(&b, "%d-%d/%d (past EOF)", h.startLine, h.endLine, h.totalLines)
	case h.singleLineTruncated:
		fmt.Fprintf(&b, "%d-%d/%d (line %d truncated)", h.startLine, h.endLine, h.totalLines, h.truncatedLine)
	case h.compressed:
		qual := "compressed"
		if h.windowed {
			qual = "windowed, compressed"
		}
		if h.budgetTruncated || h.maxCharsTruncated || (h.compressedShownLines > 0 && h.compressedShownLines < h.compressedRenderedLines) {
			fmt.Fprintf(&b, "%d-%d/%d (%s, partial; %d/%d rendered lines)",
				h.startLine, h.endLine, h.totalLines, qual, h.compressedShownLines, h.compressedRenderedLines)
		} else {
			fmt.Fprintf(&b, "%d-%d/%d (%s; %d rendered lines)",
				h.startLine, h.endLine, h.totalLines, qual, h.compressedRenderedLines)
		}
	case h.budgetWindowed || h.budgetTruncated || h.maxCharsTruncated:
		fmt.Fprintf(&b, "%d-%d/%d (partial)", h.startLine, h.endLine, h.totalLines)
	case h.windowed:
		fmt.Fprintf(&b, "%d-%d/%d (windowed)", h.startLine, h.endLine, h.totalLines)
	default:
		fmt.Fprintf(&b, "%d-%d/%d", h.startLine, h.endLine, h.totalLines)
	}
	b.WriteByte('\n')

	fmt.Fprintf(&b, "bytes: %d/%d\n", h.bytesShown, h.originalBytes)
	if h.language != "" {
		b.WriteString("language: ")
		b.WriteString(sanitizeSingleLine(h.language))
		b.WriteByte('\n')
	}
	if h.etag != "" {
		b.WriteString("etag: ")
		b.WriteString(sanitizeSingleLine(h.etag))
		b.WriteByte('\n')
	}
	if h.servedFrom != "" {
		b.WriteString("served_from: ")
		b.WriteString(sanitizeSingleLine(h.servedFrom))
		b.WriteByte('\n')
	}
	if h.viewURI != "" {
		b.WriteString("view_uri: ")
		b.WriteString(sanitizeSingleLine(h.viewURI))
		b.WriteByte('\n')
	}
	if h.dependentsHeader != "" {
		b.WriteString("dependents: ")
		b.WriteString(sanitizeSingleLine(h.dependentsHeader))
		b.WriteByte('\n')
	}
	if h.compressionPending {
		b.WriteString("compression_state: pending (source_projection_unavailable)\n")
	}
	if len(h.sourceEvidence) > 0 {
		src, _ := h.sourceEvidence["content_source"].(string)
		fmt.Fprintf(&b, "source_evidence: verified=true content_source=%s byte_count=%d\n",
			sanitizeSingleLine(src), intFromAny(h.sourceEvidence["byte_count"]))
	}
	if h.physical.requested {
		fmt.Fprintf(&b,
			"physical_evidence: resolved_path=%s file_kind=regular byte_count=%d content_sha256=%s hash_algorithm=sha256 hash_scope=full_file hash_source=disk content_source=%s disk_verified=true same_buffer_as_content=%t symlink_resolved=%t read_at=%s\n",
			sanitizeSingleLine(h.physical.resolvedPath),
			h.physical.byteCount,
			sanitizeSingleLine(h.physical.contentSHA256),
			sanitizeSingleLine(h.physical.contentSource),
			h.physical.sameBufferAsContent,
			h.physical.symlinkResolved,
			sanitizeSingleLine(h.physical.readAt),
		)
	}
	if h.singleLineTruncated {
		fmt.Fprintf(&b, "truncated_line: %d (%d/%d bytes; exceeds %d-byte display budget)\n",
			h.truncatedLine, h.truncatedLineShown, h.truncatedLineOrig, h.displayBudget)
	}
	for _, note := range h.omissions {
		kind, _ := note["kind"].(string)
		detail, _ := note["detail"].(string)
		if kind == "" || kind == "windowed" {
			continue
		}
		fmt.Fprintf(&b, "warning: [%s] %s\n", sanitizeSingleLine(kind), sanitizeSingleLine(detail))
	}
	if h.retrieveFullLine != "" {
		b.WriteString("retrieve_full_line: ")
		b.WriteString(h.retrieveFullLine)
		b.WriteByte('\n')
	}
	if h.retrieveFull != "" {
		b.WriteString("retrieve_full: ")
		b.WriteString(h.retrieveFull)
		b.WriteByte('\n')
	}
	if h.nextCall != "" {
		b.WriteString("next: ")
		b.WriteString(h.nextCall)
		b.WriteByte('\n')
	}
	return b.String()
}

type readFileTextFitInput struct {
	relPath                string
	language               string
	content                []byte
	originalBytes          int
	origHasTrailingNewline bool
	preTransformLines      int
	preMaxCharsLines       int
	windowed               bool
	winStart               int
	winEnd                 int
	winTotal               int
	requestedOffset        int
	requestedLimit         int
	compressBodies         bool
	keepSpec               string
	maxLines               int
	maxChars               int
	fidelityGlobs          string
	isBinary               bool
	bodiesElided           bool
	salienceTruncated      bool
	maxCharsTruncated      bool
	compressionPending     bool
	servedFrom             string
	viewURI                string
	dependentsHeader       string
	sourceEvidence         map[string]any
	physical               readFileTextPhysicalMeta
	baseContentAltered     bool
	baseOmissions          []map[string]any
	budget                 int
	displayBudget          int
	viewReserve            int
	facade                 bool
	allowSecrets           bool
	explicitText           bool
	viewSelector           graphview.Selector
}

type readFileTextFitOutput struct {
	content               []byte
	windowed              bool
	winStart              int
	winEnd                int
	winTotal              int
	budgetWindowed        bool
	singleLineTruncated   bool
	binaryBudgetTruncated bool
	budgetTruncated       bool
	budgetOmission        map[string]any
	header                readFileTextHeaderSpec
}

func fitReadFileTextWindow(in readFileTextFitInput) readFileTextFitOutput {
	out := readFileTextFitOutput{
		content:  in.content,
		windowed: in.windowed,
		winStart: in.winStart,
		winEnd:   in.winEnd,
		winTotal: in.winTotal,
	}

	fitBudget := in.budget
	if fitBudget > 0 && in.viewReserve > 0 {
		fitBudget = max(1, fitBudget-in.viewReserve)
	}
	displayBudget := in.displayBudget
	if displayBudget <= 0 {
		displayBudget = in.budget
	}

	compressed := in.bodiesElided || in.salienceTruncated
	transformed := compressed || in.maxCharsTruncated
	transformedTrailingNL := transformed && bytes.HasSuffix(in.content, []byte("\n"))
	pastEOF := in.windowed && in.winStart > in.winEnd

	var lines []string
	strippedTrailingNL := false
	if !in.isBinary && !pastEOF && (in.windowed || len(in.content) > 0) {
		lines = strings.Split(string(in.content), "\n")
		if ((!transformed && !in.windowed && in.origHasTrailingNewline) || transformedTrailingNL) && len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
			strippedTrailingNL = true
		}
	}
	lineCount := len(lines)

	var startLine, endLine, totalLines int
	switch {
	case in.isBinary:
		startLine, endLine, totalLines = 0, 0, 0
	case pastEOF:
		startLine, endLine, totalLines = in.winStart, in.winEnd, in.winTotal
	case lineCount == 0:
		startLine, endLine, totalLines = 0, 0, 0
	default:
		if in.windowed {
			startLine = in.winStart
			totalLines = in.winTotal
			if compressed {
				endLine = in.winEnd
			} else {
				endLine = startLine + lineCount - 1
			}
		} else {
			startLine = 1
			switch {
			case compressed && in.preTransformLines > 0:
				totalLines = in.preTransformLines
				endLine = in.preTransformLines
			case in.maxCharsTruncated && in.preMaxCharsLines > 0:
				totalLines = in.preMaxCharsLines
				endLine = startLine + lineCount - 1
			default:
				totalLines = lineCount
				endLine = startLine + lineCount - 1
			}
		}
	}

	appendFinalNewline := func(sliceLen, sliceEndLine int) bool {
		if sliceLen <= 0 || in.isBinary {
			return false
		}
		if transformed {
			return sliceLen < lineCount || transformedTrailingNL
		}
		return sliceEndLine < totalLines || in.origHasTrailingNewline
	}
	renderLineSlice := func(slice []string, sliceEndLine int) []byte {
		if len(slice) == 0 {
			return nil
		}
		joined := strings.Join(slice, "\n")
		if appendFinalNewline(len(slice), sliceEndLine) {
			joined += "\n"
		}
		return []byte(joined)
	}

	makeBaseHeader := func(
		start, end, total, bytesShown int,
		windowed, budgetWin, singleTrunc, budgetTrunc, binTrunc bool,
		extraOmission map[string]any,
		truncLine, truncShown, truncOrig int,
		retrieveFullLine, retrieveFull, nextCall string,
	) readFileTextHeaderSpec {
		omissions := in.baseOmissions
		if extraOmission != nil {
			omissions = make([]map[string]any, len(in.baseOmissions)+1)
			copy(omissions, in.baseOmissions)
			omissions[len(in.baseOmissions)] = extraOmission
		}
		phys := in.physical
		if phys.requested {
			altered := in.baseContentAltered || windowed || budgetWin || singleTrunc || budgetTrunc || binTrunc
			phys.sameBufferAsContent = !altered
			if phys.readAt == "" {
				phys.readAt = readFileReadAtPlaceholder
			}
		}
		return readFileTextHeaderSpec{
			relPath:                 in.relPath,
			startLine:               start,
			endLine:                 end,
			totalLines:              total,
			pastEOF:                 pastEOF,
			windowed:                windowed,
			budgetWindowed:          budgetWin,
			singleLineTruncated:     singleTrunc,
			budgetTruncated:         budgetTrunc || binTrunc,
			binary:                  in.isBinary,
			maxCharsTruncated:       in.maxCharsTruncated,
			compressed:              compressed,
			compressedShownLines:    lineCount,
			compressedRenderedLines: lineCount,
			bytesShown:              bytesShown,
			originalBytes:           in.originalBytes,
			language:                in.language,
			etag:                    readFileETagPlaceholder,
			servedFrom:              in.servedFrom,
			viewURI:                 in.viewURI,
			dependentsHeader:        in.dependentsHeader,
			compressionPending:      in.compressionPending,
			sourceEvidence:          in.sourceEvidence,
			physical:                phys,
			truncatedLine:           truncLine,
			truncatedLineShown:      truncShown,
			truncatedLineOrig:       truncOrig,
			displayBudget:           displayBudget,
			omissions:               omissions,
			retrieveFullLine:        retrieveFullLine,
			retrieveFull:            retrieveFull,
			nextCall:                nextCall,
		}
	}

	baseCallOpts := func() readFileCallOptions {
		return readFileCallOptions{
			facade:       in.facade,
			path:         in.relPath,
			allowSecrets: in.allowSecrets,
			explicitText: in.explicitText,
			viewSelector: in.viewSelector,
		}
	}
	retrieveFullCall := func() string {
		opts := baseCallOpts()
		opts.offset = in.requestedOffset
		opts.limit = in.requestedLimit
		opts.compressBodies = in.compressBodies
		opts.keepSpec = in.keepSpec
		opts.maxLines = in.maxLines
		opts.maxChars = in.maxChars
		opts.fidelityGlobs = in.fidelityGlobs
		opts.disableBudget = true
		return formatReadFileCall(opts)
	}
	// budgetNextLimit carries the remaining lines when the caller asked for an
	// explicit bounded range (limit > 0) so follow-up pages stop at the caller's
	// requested end instead of running to EOF; unbounded reads omit limit so
	// subsequent pages adaptively pack the full inline budget.
	budgetNextLimit := func(curEnd int) int {
		if in.windowed && in.requestedLimit > 0 {
			if curEnd < in.winEnd {
				return in.winEnd - curEnd
			}
			return in.requestedLimit
		}
		return 0
	}
	callerNextCall := func(curEnd int) string {
		if in.isBinary || transformed || lineCount == 0 || curEnd >= totalLines {
			return ""
		}
		opts := baseCallOpts()
		opts.offset = curEnd + 1
		if in.requestedLimit > 0 {
			opts.limit = in.requestedLimit
		}
		return formatReadFileCall(opts)
	}

	// Binary path: preserve raw bytes up to fitBudget without emitting max_chars=0.
	if in.isBinary {
		hdr := makeBaseHeader(0, 0, 0, len(in.content), in.windowed, false, false, false, false, nil, 0, 0, 0, "", "", "")
		if fitBudget > 0 && len(formatReadFileTextHeader(hdr))+len("---\n")+len(in.content) > fitBudget {
			retrieveFull := retrieveFullCall()
			om := omission("budget_truncated", fmt.Sprintf("binary response bounded to %d-byte display budget; pass %s for full output", displayBudget, disableBudgetFlagName(in.facade)))
			shown := len(in.content)
			var capped []byte
			for iter := 0; iter < 2; iter++ {
				hdr = makeBaseHeader(0, 0, 0, shown, in.windowed, false, false, false, true, om, 0, 0, 0, "", retrieveFull, "")
				avail := fitBudget - len(formatReadFileTextHeader(hdr)) - len("---\n")
				if avail <= 0 {
					capped = nil
					hdr.bytesShown = 0
					break
				}
				if avail > len(in.content) {
					avail = len(in.content)
				}
				capped = in.content[:avail]
				shown = len(capped)
				hdr.bytesShown = shown
				if len(formatReadFileTextHeader(hdr))+len("---\n")+shown <= fitBudget {
					break
				}
			}
			out.content = capped
			out.binaryBudgetTruncated = true
			out.budgetTruncated = true
			out.budgetOmission = om
			out.header = hdr
			return out
		}
		out.header = hdr
		return out
	}

	// Empty file or past-EOF window: no lines to fit.
	if lineCount == 0 {
		out.content = nil
		out.header = makeBaseHeader(startLine, endLine, totalLines, 0, in.windowed, false, false, false, false, nil, 0, 0, 0, "", "", "")
		return out
	}

	// Measure full body length in O(1) before allocating the joined suffix.
	fullBodyLen := len(in.content)
	if strippedTrailingNL {
		fullBodyLen--
	}
	if appendFinalNewline(lineCount, endLine) {
		fullBodyLen++
	}
	fullHdr := makeBaseHeader(startLine, endLine, totalLines, fullBodyLen, in.windowed, false, false, false, false, nil, 0, 0, 0, "", "", callerNextCall(endLine))

	// Budget disabled (max_bytes: 0 / max_tokens: 0) or everything fits cleanly.
	if fitBudget <= 0 || len(formatReadFileTextHeader(fullHdr))+len("---\n")+fullBodyLen <= fitBudget {
		out.content = renderLineSlice(lines, endLine)
		out.header = fullHdr
		if in.windowed && in.maxCharsTruncated && !in.bodiesElided && !in.salienceTruncated {
			out.winEnd = out.header.endLine
		}
		return out
	}

	// Precompute line prefix byte lengths only up to fitBudget so large files
	// stop scanning as soon as cumulative bytes exceed the display cap.
	prefixBytes := make([]int, 1, min(lineCount+1, 256))
	maxFitLines := 0
	for i, line := range lines {
		next := prefixBytes[i] + len(line)
		prefixBytes = append(prefixBytes, next)
		if next+i > fitBudget {
			break
		}
		maxFitLines = i + 1
	}
	sliceLen := func(k int) int {
		if k <= 0 {
			return 0
		}
		n := prefixBytes[k] + (k - 1)
		if appendFinalNewline(k, startLine+k-1) {
			n++
		}
		return n
	}

	// Transformed content (compress_bodies / max_lines / max_chars) no longer maps
	// 1:1 to raw file lines: cap to complete rendered lines without emitting next:.
	if transformed {
		retrieveFull := retrieveFullCall()
		om := omission("budget_truncated", fmt.Sprintf("response bounded to %d-byte display budget; pass %s for full output", displayBudget, disableBudgetFlagName(in.facade)))
		transformedHeader := func(shownLines, bytesShown int) readFileTextHeaderSpec {
			hdrEnd := endLine
			if !compressed {
				hdrEnd = startLine + max(1, shownLines) - 1
			}
			hdr := makeBaseHeader(startLine, hdrEnd, totalLines, bytesShown, in.windowed, false, false, true, false, om, 0, 0, 0, "", retrieveFull, "")
			hdr.compressedShownLines = shownLines
			return hdr
		}
		bestK := 0
		lo, hi := 1, min(lineCount-1, maxFitLines)
		for lo <= hi {
			mid := lo + (hi-lo)/2
			blen := sliceLen(mid)
			hdr := transformedHeader(mid, blen)
			if len(formatReadFileTextHeader(hdr))+len("---\n")+blen <= fitBudget {
				bestK = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		if bestK >= 1 {
			body := renderLineSlice(lines[:bestK], startLine+bestK-1)
			out.content = body
			out.budgetTruncated = true
			out.budgetOmission = om
			out.header = transformedHeader(bestK, len(body))
			if in.windowed && !compressed {
				out.winEnd = out.header.endLine
			}
			return out
		}
		// Even the first transformed line exceeded fitBudget: take a UTF-8-safe prefix.
		shown := len(lines[0])
		var prefix []byte
		var hdr readFileTextHeaderSpec
		for iter := 0; iter < 2; iter++ {
			hdr = transformedHeader(1, shown)
			avail := fitBudget - len(formatReadFileTextHeader(hdr)) - len("---\n")
			if avail <= 0 {
				prefix = nil
				hdr.bytesShown = 0
				hdr.compressedShownLines = 0
				break
			}
			prefix, _ = capReadFileContent([]byte(lines[0]), avail, false)
			shown = len(prefix)
			hdr.bytesShown = shown
			if len(formatReadFileTextHeader(hdr))+len("---\n")+shown <= fitBudget {
				break
			}
		}
		out.content = prefix
		out.budgetTruncated = true
		out.budgetOmission = om
		out.header = hdr
		if in.windowed && !compressed {
			out.winEnd = out.header.endLine
		}
		return out
	}

	// Normal source lines with exact 1-based coordinates: find largest k in [1..min(lineCount-1, maxFitLines)].
	makeBudgetWindowHeader := func(k int) (readFileTextHeaderSpec, map[string]any) {
		curEnd := startLine + k - 1
		blen := sliceLen(k)
		om := omission("budget_windowed", fmt.Sprintf("response bounded to %d-byte display budget (lines %d-%d of %d); follow next call or pass max_bytes:0", displayBudget, startLine, curEnd, totalLines))
		nextOpts := baseCallOpts()
		nextOpts.offset = curEnd + 1
		nextOpts.limit = budgetNextLimit(curEnd)
		nextCall := formatReadFileCall(nextOpts)
		hdr := makeBaseHeader(startLine, curEnd, totalLines, blen, true, true, false, false, false, om, 0, 0, 0, "", "", nextCall)
		return hdr, om
	}

	bestK := 0
	lo, hi := 1, min(lineCount-1, maxFitLines)
	for lo <= hi {
		mid := lo + (hi-lo)/2
		hdr, _ := makeBudgetWindowHeader(mid)
		if len(formatReadFileTextHeader(hdr))+len("---\n")+sliceLen(mid) <= fitBudget {
			bestK = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}

	if bestK >= 1 {
		curEnd := startLine + bestK - 1
		body := renderLineSlice(lines[:bestK], curEnd)
		hdr, om := makeBudgetWindowHeader(bestK)
		hdr.bytesShown = len(body)
		out.content = body
		out.windowed = true
		out.winStart = startLine
		out.winEnd = curEnd
		out.winTotal = totalLines
		out.budgetWindowed = true
		out.budgetOmission = om
		out.header = hdr
		return out
	}

	// Single over-budget line (AC-2): line startLine alone exceeds fitBudget.
	lineNum := startLine
	origLineBytes := len(lines[0])
	fullLineOpts := baseCallOpts()
	fullLineOpts.offset = lineNum
	fullLineOpts.limit = 1
	fullLineOpts.disableBudget = true
	retrieveFullLine := formatReadFileCall(fullLineOpts)
	nextCall := ""
	followHint := "follow retrieve_full_line"
	boundedRangeExhausted := in.windowed && in.requestedLimit > 0 && lineNum >= in.winEnd
	if lineNum < totalLines && !boundedRangeExhausted {
		nextOpts := baseCallOpts()
		nextOpts.offset = lineNum + 1
		nextOpts.limit = budgetNextLimit(lineNum)
		nextCall = formatReadFileCall(nextOpts)
		followHint = "follow retrieve_full_line or next"
	}
	shown := origLineBytes
	var prefix []byte
	var hdr readFileTextHeaderSpec
	var lineOm map[string]any
	for iter := 0; iter < 2; iter++ {
		lineOm = omission("line_truncated", fmt.Sprintf("line %d is %d bytes (exceeds %d-byte display budget); returned %d bytes — %s", lineNum, origLineBytes, displayBudget, shown, followHint))
		hdr = makeBaseHeader(lineNum, lineNum, totalLines, shown, true, false, true, false, false, lineOm, lineNum, shown, origLineBytes, retrieveFullLine, "", nextCall)
		avail := fitBudget - len(formatReadFileTextHeader(hdr)) - len("---\n")
		if avail <= 0 {
			prefix = nil
			lineOm = omission("line_truncated", fmt.Sprintf("line %d is %d bytes (exceeds %d-byte display budget); returned 0 bytes — %s", lineNum, origLineBytes, displayBudget, followHint))
			hdr = makeBaseHeader(lineNum, lineNum, totalLines, 0, true, false, true, false, false, lineOm, lineNum, 0, origLineBytes, retrieveFullLine, "", nextCall)
			break
		}
		prefix, _ = capReadFileContent([]byte(lines[0]), avail, false)
		shown = len(prefix)
		lineOm = omission("line_truncated", fmt.Sprintf("line %d is %d bytes (exceeds %d-byte display budget); returned %d bytes — %s", lineNum, origLineBytes, displayBudget, shown, followHint))
		hdr = makeBaseHeader(lineNum, lineNum, totalLines, shown, true, false, true, false, false, lineOm, lineNum, shown, origLineBytes, retrieveFullLine, "", nextCall)
		if len(formatReadFileTextHeader(hdr))+len("---\n")+shown <= fitBudget {
			break
		}
	}
	out.content = prefix
	out.windowed = true
	out.winStart = lineNum
	out.winEnd = lineNum
	out.winTotal = totalLines
	out.singleLineTruncated = true
	out.budgetOmission = lineOm
	out.header = hdr
	return out
}

func disableBudgetFlagName(facade bool) string {
	if facade {
		return "output:{max_bytes:0}"
	}
	return "max_bytes:0"
}

func (s *Server) renderReadFileText(ctx context.Context, result map[string]any, meta readFileTextFitOutput) *mcp.CallToolResult {
	hdr := meta.header
	if etag, ok := result["etag"].(string); ok {
		hdr.etag = etag
	}
	if depsHeader, ok := result["dependents_header"].(string); ok && depsHeader != "" {
		hdr.dependentsHeader = depsHeader
	}
	if hdr.physical.requested {
		if readAt, ok := result["read_at"].(string); ok && readAt != "" {
			hdr.physical.readAt = readAt
		}
		if sameBuf, ok := result["same_buffer_as_content"].(bool); ok {
			hdr.physical.sameBufferAsContent = sameBuf
		}
	}
	if oms, ok := result["omissions"].([]map[string]any); ok {
		hdr.omissions = oms
	}
	contentStr, _ := result["content"].(string)
	hdr.bytesShown = len(contentStr)

	headerText := formatReadFileTextHeader(hdr)
	var out strings.Builder
	out.Grow(len(headerText) + len("---\n") + len(contentStr))
	out.WriteString(headerText)
	out.WriteString("---\n")
	out.WriteString(contentStr)

	if view := requestViewFromContext(ctx); view != nil {
		view.textReadResponse = true
	}
	return mcp.NewToolResultText(out.String())
}

// respondSearchText renders search_text / search.text results in line-addressable
// text mode when negotiated, or delegates verbatim to respondScopedJSONOrTOON.
func (s *Server) respondSearchText(ctx context.Context, req mcp.CallToolRequest, resp map[string]any, matches []enrichedTextMatch, resolved ResolvedScope, paths []string) (*mcp.CallToolResult, error) {
	if len(matches) == 0 && slices.ContainsFunc(paths, graphpath.IsGlob) {
		note, _ := resp["scope_note"].(string)
		resp["scope_note"] = strings.TrimSpace(note + " Bare globs match basenames; use **/ to span directories in a path. Index exclusions still apply.")
	}
	if !s.useTextReadFormat(ctx, req) {
		return s.respondScopedJSONOrTOON(ctx, req, resp, resolved)
	}
	rendered, shownCount := s.renderSearchText(ctx, req, resp, matches, resolved)
	recordQueryResultCount(ctx, shownCount)
	if view := requestViewFromContext(ctx); view != nil {
		view.textReadResponse = true
	}
	return withScopeResult(mcp.NewToolResultText(rendered), nil, resolved)
}

func searchMatchSymbolLabel(m enrichedTextMatch) string {
	if m.SymbolID != "" {
		prefix := m.Path + "::"
		if strings.HasPrefix(m.SymbolID, prefix) {
			if trimmed := strings.TrimPrefix(m.SymbolID, prefix); trimmed != "" {
				return trimmed
			}
		}
		if m.SymbolName != "" {
			return m.SymbolName
		}
		return m.SymbolID
	}
	return m.SymbolName
}

func formatSearchTextMatchRow(m enrichedTextMatch) string {
	p := sanitizeSingleLine(m.Path)
	text := sanitizeSingleLine(m.Text)
	if sym := searchMatchSymbolLabel(m); sym != "" {
		return fmt.Sprintf("%s:%d [%s] %s", p, m.Line, sanitizeSingleLine(sym), text)
	}
	return fmt.Sprintf("%s:%d %s", p, m.Line, text)
}

// Suggest regex only for a likely word|word alternation, not an escaped
// pipe, a character class, a shell pipeline or a logical OR. Never retry it.
func suggestSearchRegexp(req mcp.CallToolRequest, query string) bool {
	i := strings.IndexByte(query, '|')
	if i <= 0 || i+1 == len(query) || !isIdentByte(query[i-1]) || !isIdentByte(query[i+1]) || strings.ContainsAny(query, "[]") {
		return false
	}
	args := req.GetArguments()
	_, explicitFormat := args["format"]
	_, explicitMode := args["regexp"]
	return !explicitFormat && !explicitMode
}

func (s *Server) renderSearchText(ctx context.Context, req mcp.CallToolRequest, resp map[string]any, matches []enrichedTextMatch, resolved ResolvedScope) (string, int) {
	budget := s.effectiveToolBudget(ctx, "search_text", req)
	displayBudget := displayBudgetForNotice(ctx, budget)
	fitBudget := budget
	if fitBudget > 0 {
		if viewReserve := viewRiderReserveBytes(ctx); viewReserve > 0 {
			fitBudget = max(1, fitBudget-viewReserve)
		}
	}

	var maxTokens int
	if tb, reserved := ctx.Value(toolFreshnessBudgetKey{}).(toolFreshnessBudget); reserved {
		if tb.source == budgetSourceTokens && tb.sourceVal > 0 {
			maxTokens = tb.sourceVal
		}
	} else if src, val := resolveBudgetSource(req); src == budgetSourceTokens && val > 0 {
		maxTokens = val
	}

	query, _ := resp["query"].(string)
	limitTruncated, _ := resp["_truncated_by_limit"].(bool)
	limitApplied := intFromAny(resp["_limit_applied"])
	limitRequested := intFromAny(resp["_limit_requested"])
	scopeNote, _ := resp["scope_note"].(string)
	indexWarning, _ := resp["index_warning"].(map[string]any)
	sourceEvidence, _ := resp["source_evidence"].(map[string]any)
	grantEvidence, _ := resp["grant_evidence"].(map[string]any)

	facade := isFacadeCall(ctx)
	explicitText := s.explicitTextFormatOverride(ctx, req)
	viewSel := explicitRequestViewSelector(ctx)

	pathHint := "path, repo, project, or scope"
	limitHint := "limit"
	budgetHint := "limit / max_bytes"
	zeroBudgetHint := "max_bytes:0"
	if facade {
		pathHint = "options.path, repo, project, or scope"
		limitHint = "options.limit"
		budgetHint = "options.limit / output.max_bytes"
		zeroBudgetHint = "output.max_bytes:0"
	}

	limitClause := fmt.Sprintf("limit=%d", limitApplied)
	if limitRequested > limitApplied {
		limitClause = fmt.Sprintf("limit=%d requested=%d", limitApplied, limitRequested)
	}
	budgetClause := fmt.Sprintf("byte budget=%d", displayBudget)
	if maxTokens > 0 {
		budgetClause = fmt.Sprintf("byte budget=%d max_tokens=%d", displayBudget, maxTokens)
	}

	appliedScope := scopeApplied(resolved)
	sourceCoverage, _ := sourceEvidence["coverage"].(string)
	sourcePartialReason, _ := sourceEvidence["partial_reason"].(string)
	grantCoverage, _ := grantEvidence["coverage"].(string)
	grantPartialReason, _ := grantEvidence["partial_reason"].(string)
	formatHeader := func(shown, total int, byteTruncated, lineTruncated bool) string {
		var b strings.Builder
		b.Grow(320)
		b.WriteString("query: ")
		b.WriteString(sanitizeSingleLine(query))
		b.WriteByte('\n')

		var partialNotes []string
		if sourceCoverage == "partial" {
			reason := sourcePartialReason
			if reason == "" {
				reason = "deadline_exceeded"
			}
			if total == 0 {
				partialNotes = append(partialNotes, fmt.Sprintf("partial coverage: %s; count_is_exact=false; zero matches does not establish absence", reason))
			} else {
				partialNotes = append(partialNotes, fmt.Sprintf("partial coverage: %s; count_is_exact=false; count is a floor", reason))
			}
		}
		if grantCoverage == "partial" {
			reason := grantPartialReason
			if reason == "" {
				reason = "deadline_exceeded"
			}
			if total == 0 {
				partialNotes = append(partialNotes, fmt.Sprintf("grant coverage partial: %s; count_is_exact=false; zero matches does not establish absence", reason))
			} else {
				partialNotes = append(partialNotes, fmt.Sprintf("grant coverage partial: %s; count_is_exact=false", reason))
			}
		}
		if len(partialNotes) == 0 {
			if note, _ := resp["partial_note"].(string); note != "" {
				partialNotes = append(partialNotes, sanitizeSingleLine(note))
			}
		}
		partialHeader := strings.Join(partialNotes, "; ")

		var countLine string
		switch {
		case !limitTruncated && !byteTruncated:
			countLine = fmt.Sprintf("matches: %d", total)
		case limitTruncated && !byteTruncated:
			countLine = fmt.Sprintf("matches: %d (truncated by match %s; count is a floor — narrow with %s, or raise %s)",
				total, limitClause, pathHint, limitHint)
		case !limitTruncated && byteTruncated:
			omitted := total - shown
			switch {
			case lineTruncated && omitted > 0:
				countLine = fmt.Sprintf("matches: %d/%d (truncated by %s; matching line truncated; %d more matches omitted — narrow with %s, or adjust %s)",
					shown, total, budgetClause, omitted, pathHint, budgetHint)
			case lineTruncated || omitted == 0:
				countLine = fmt.Sprintf("matches: %d/%d (truncated by %s; matching line truncated — pass %s or inspect line directly)",
					shown, total, budgetClause, zeroBudgetHint)
			default:
				countLine = fmt.Sprintf("matches: %d/%d (truncated by %s; %d more matches omitted — narrow with %s, or adjust %s)",
					shown, total, budgetClause, omitted, pathHint, budgetHint)
			}
		default:
			if lineTruncated {
				countLine = fmt.Sprintf("matches: %d/%d+ (truncated by match %s and %s; matching line truncated — narrow with %s, or adjust %s)",
					shown, total, limitClause, budgetClause, pathHint, budgetHint)
			} else {
				countLine = fmt.Sprintf("matches: %d/%d+ (truncated by match %s and %s — narrow with %s, or adjust %s)",
					shown, total, limitClause, budgetClause, pathHint, budgetHint)
			}
		}
		if partialHeader != "" {
			if strings.HasSuffix(countLine, ")") {
				countLine = strings.TrimSuffix(countLine, ")") + "; " + partialHeader + ")"
			} else {
				countLine += " (" + partialHeader + ")"
			}
		}
		b.WriteString(countLine)
		b.WriteByte('\n')

		if len(resolved.RepoAllow) > 0 || appliedScope != "" {
			fmt.Fprintf(&b, "scope: %s (widen with repo:\"*\" or project:<name> or scope:<name>)\n", sanitizeSingleLine(appliedScope))
		}
		if scopeNote != "" {
			fmt.Fprintf(&b, "scope_note: %s\n", sanitizeSingleLine(scopeNote))
		}
		if len(indexWarning) > 0 {
			msg, _ := indexWarning["message"].(string)
			fmt.Fprintf(&b, "warning: [index_incomplete] %s (failed=%d, unreadable=%d)\n",
				sanitizeSingleLine(msg),
				intFromAny(indexWarning["failed_file_count"]),
				intFromAny(indexWarning["unreadable_file_count"]),
			)
		}
		if len(sourceEvidence) > 0 {
			verified, _ := sourceEvidence["verified"].(bool)
			complete, _ := sourceEvidence["corpus_complete"].(bool)
			if sourcePartialReason != "" {
				fmt.Fprintf(&b, "source_evidence: verified=%t corpus_complete=%t files_scanned=%d coverage=%s partial_reason=%s\n",
					verified, complete, intFromAny(sourceEvidence["files_scanned"]), sourceEvidence["coverage"], sanitizeSingleLine(sourcePartialReason))
			} else {
				fmt.Fprintf(&b, "source_evidence: verified=%t corpus_complete=%t files_scanned=%d coverage=%s\n",
					verified, complete, intFromAny(sourceEvidence["files_scanned"]), sourceEvidence["coverage"])
			}
		}
		if len(grantEvidence) > 0 {
			verified, _ := grantEvidence["verified_per_file"].(bool)
			snapshot, _ := grantEvidence["snapshot"].(bool)
			if grantCoverage != "" {
				if grantPartialReason != "" {
					fmt.Fprintf(&b, "grant_evidence: verified_per_file=%t snapshot=%t files_scanned=%d coverage=%s partial_reason=%s\n",
						verified, snapshot, intFromAny(grantEvidence["files_scanned"]), sanitizeSingleLine(grantCoverage), sanitizeSingleLine(grantPartialReason))
				} else {
					fmt.Fprintf(&b, "grant_evidence: verified_per_file=%t snapshot=%t files_scanned=%d coverage=%s\n",
						verified, snapshot, intFromAny(grantEvidence["files_scanned"]), sanitizeSingleLine(grantCoverage))
				}
			} else {
				fmt.Fprintf(&b, "grant_evidence: verified_per_file=%t snapshot=%t files_scanned=%d\n",
					verified, snapshot, intFromAny(grantEvidence["files_scanned"]))
			}
		}
		const hint = "hint: text is literal; for regex use options.regexp:true\n"
		if total == 0 && facade && !limitTruncated && (fitBudget <= 0 || b.Len()+len(hint) <= fitBudget) && suggestSearchRegexp(req, query) {
			b.WriteString(hint)
		}
		return b.String()
	}

	if len(matches) == 0 {
		return formatHeader(0, 0, false, false), 0
	}

	rows := make([]string, len(matches))
	prefixBytes := make([]int, len(matches)+1)
	for i, m := range matches {
		rows[i] = formatSearchTextMatchRow(m)
		prefixBytes[i+1] = prefixBytes[i] + len(rows[i]) + 1 // each row followed by '\n'
	}

	emitRows := func(hdr string, slice []string) string {
		var out strings.Builder
		out.Grow(len(hdr) + len("---\n") + prefixBytes[len(slice)])
		out.WriteString(hdr)
		out.WriteString("---\n")
		for _, r := range slice {
			out.WriteString(r)
			out.WriteByte('\n')
		}
		return out.String()
	}

	fullHdr := formatHeader(len(matches), len(matches), false, false)
	if fitBudget <= 0 || len(fullHdr)+len("---\n")+prefixBytes[len(matches)] <= fitBudget {
		return emitRows(fullHdr, rows), len(matches)
	}

	// When a multi-match search exceeds fitBudget, cap any individual oversized
	// row (such as a minified JS bundle hit) to maxSearchTextRowBytes with an
	// intact inspect-full-line hint so a single long match at row >= 1 cannot
	// hide all subsequent matches.
	truncatedPrefix := make([]int, len(matches)+1)
	if len(matches) > 1 {
		for i, m := range matches {
			truncatedPrefix[i+1] = truncatedPrefix[i]
			if len(rows[i]) > maxSearchTextRowBytes {
				if shortened, ok := formatTruncatedSearchRow(rows[i], m.Path, m.Line, maxSearchTextRowBytes, facade, explicitText, false, viewSel); ok {
					rows[i] = shortened
					truncatedPrefix[i+1]++
				}
			}
			prefixBytes[i+1] = prefixBytes[i] + len(rows[i]) + 1
		}
	}

	bestK := 0
	lo, hi := 1, len(matches)
	for lo <= hi {
		mid := lo + (hi-lo)/2
		hdr := formatHeader(mid, len(matches), true, truncatedPrefix[mid] > 0)
		if len(hdr)+len("---\n")+prefixBytes[mid] <= fitBudget {
			bestK = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}

	if bestK >= 1 {
		hdr := formatHeader(bestK, len(matches), true, truncatedPrefix[bestK] > 0)
		return emitRows(hdr, rows[:bestK]), bestK
	}

	// Single over-budget first match: emit UTF-8-safe prefix plus intact full-line inspection hint.
	hdr := formatHeader(1, len(matches), true, true)
	maxRowBytes := fitBudget - len(hdr) - len("---\n") - 1
	if row0, ok := formatTruncatedSearchRow(rows[0], matches[0].Path, matches[0].Line, maxRowBytes, facade, explicitText, truncatedPrefix[1] > 0, viewSel); ok {
		return hdr + "---\n" + row0 + "\n", 1
	}
	return formatHeader(0, len(matches), true, false), 0
}

const searchRowTruncatedSuffixPrefix = " ... [truncated; inspect full line: "

func parseSearchRowPathAndLine(row string) (string, int, bool) {
	for i := 0; i < len(row); i++ {
		if row[i] != ':' {
			continue
		}
		j := i + 1
		for j < len(row) && row[j] >= '0' && row[j] <= '9' {
			j++
		}
		if j > i+1 && (j == len(row) || row[j] == ' ') {
			n, err := strconv.Atoi(row[i+1 : j])
			if err == nil && n > 0 {
				return row[:i], n, true
			}
		}
	}
	return "", 0, false
}

func stripSearchRowTruncatedSuffix(row string) (base, existingCall string) {
	if !strings.HasSuffix(row, "]") {
		return row, ""
	}
	idx := strings.LastIndex(row, searchRowTruncatedSuffixPrefix)
	if idx < 0 {
		return row, ""
	}
	call := row[idx+len(searchRowTruncatedSuffixPrefix) : len(row)-1]
	if !strings.HasPrefix(call, "read(") && !strings.HasPrefix(call, "read_file(") {
		return row, ""
	}
	return row[:idx], call
}

// formatTruncatedSearchRow fits a single oversized match row into maxRowBytes
// (excluding trailing '\n') while preserving the intact inspect-full-line call
// suffix. Returns ("", false) when even `<path>:<line>` + suffix cannot fit.
// Only pass reuseExistingCall=true when rawRow was already truncated by
// renderSearchText so untrusted source text cannot inject an inspect call.
func formatTruncatedSearchRow(rawRow, path string, line, maxRowBytes int, facade, explicitText, reuseExistingCall bool, viewSel graphview.Selector) (string, bool) {
	if maxRowBytes <= 0 || path == "" || line <= 0 {
		return "", false
	}
	baseRow := rawRow
	existingCall := ""
	if reuseExistingCall {
		baseRow, existingCall = stripSearchRowTruncatedSuffix(rawRow)
	}
	inspectCall := existingCall
	if inspectCall == "" || viewSel.Kind != "" {
		inspectCall = formatReadFileCall(readFileCallOptions{
			facade:        facade,
			path:          path,
			offset:        line,
			limit:         1,
			disableBudget: true,
			explicitText:  explicitText,
			viewSelector:  viewSel,
		})
	}
	suffix := searchRowTruncatedSuffixPrefix + inspectCall + "]"
	minPrefix := fmt.Sprintf("%s:%d", sanitizeSingleLine(path), line)
	if len(minPrefix)+len(suffix) > maxRowBytes {
		return "", false
	}
	avail := maxRowBytes - len(suffix)
	prefix, _ := capReadFileContent([]byte(baseRow), avail, false)
	if len(prefix) < len(minPrefix) {
		prefix = []byte(minPrefix)
	}
	return string(prefix) + suffix, true
}

func hasLocalizationContract(res *mcp.CallToolResult) bool {
	if res == nil {
		return false
	}
	if res.Meta != nil && res.Meta.AdditionalFields[localizationHostMetaKey] != nil {
		return true
	}
	if structured, ok := res.StructuredContent.(map[string]any); ok {
		_, hasComp := structured["completion"]
		_, hasTerm := structured["terminal"]
		return hasComp && hasTerm
	}
	return false
}

func splitLeadingRiderPrefix(body string) (riderPrefix, rest string) {
	prefixEnd := 0
	for prefixEnd < len(body) {
		nextNL := strings.IndexByte(body[prefixEnd:], '\n')
		var candidate string
		if nextNL < 0 {
			candidate = body[prefixEnd:]
		} else {
			candidate = body[prefixEnd : prefixEnd+nextNL]
		}
		if !isLeadingRiderLine(candidate) {
			break
		}
		if nextNL < 0 {
			prefixEnd = len(body)
		} else {
			prefixEnd += nextNL + 1
		}
	}
	return body[:prefixEnd], body[prefixEnd:]
}

func looksLikeRenderedTextReadOrSearch(res *mcp.CallToolResult) bool {
	text, ok := singleTextContent(res)
	if !ok || text == "" {
		return false
	}
	_, rest := splitLeadingRiderPrefix(text)
	first, after, hasNL := strings.Cut(rest, "\n")
	if !hasNL {
		return false
	}
	second, _, _ := strings.Cut(after, "\n")
	return (strings.HasPrefix(first, "path: ") && strings.HasPrefix(second, "lines: ")) ||
		(strings.HasPrefix(first, "query: ") && strings.HasPrefix(second, "matches: "))
}

// collapseRenderedTextToZeroRows collapses a rendered read_file or search_text
// payload to its compact 0-row/0-line header (preserving leading rider lines)
// so a mandatory trailing localization contract can always be appended cleanly.
func collapseRenderedTextToZeroRows(text string) string {
	riderPrefix, rest := splitLeadingRiderPrefix(text)
	if strings.HasPrefix(rest, "query: ") {
		hdrText := rest
		rowCount := 0
		if h, body, hasSep := strings.Cut(rest, "\n---\n"); hasSep {
			hdrText = h
			if trimmed := strings.TrimSuffix(body, "\n"); trimmed != "" {
				rowCount = strings.Count(trimmed, "\n") + 1
			}
		}
		hdrLines := strings.Split(strings.TrimSuffix(hdrText, "\n"), "\n")
		out := make([]string, len(hdrLines))
		for i, line := range hdrLines {
			if strings.HasPrefix(line, "matches: ") {
				val := strings.TrimPrefix(line, "matches: ")
				total := rowCount
				countTok := val
				if sp := strings.IndexByte(countTok, ' '); sp >= 0 {
					countTok = countTok[:sp]
				}
				isFloor := strings.HasSuffix(countTok, "+") || strings.Contains(val, "truncated by match ")
				if _, rhs, hasSlash := strings.Cut(countTok, "/"); hasSlash {
					rhs = strings.TrimSuffix(rhs, "+")
					if n, err := strconv.Atoi(rhs); err == nil && n > total {
						total = n
					}
				} else if n, err := strconv.Atoi(strings.TrimSuffix(countTok, "+")); err == nil && n > total {
					total = n
				}
				switch {
				case total == 0:
					out[i] = line
				case isFloor:
					out[i] = fmt.Sprintf("matches: 0/%d+ (truncated by byte budget)", total)
				default:
					out[i] = fmt.Sprintf("matches: 0/%d (truncated by byte budget; %d more matches omitted)", total, total)
				}
			} else {
				out[i] = line
			}
		}
		return riderPrefix + strings.Join(out, "\n") + "\n"
	}
	if strings.HasPrefix(rest, "path: ") {
		hdrText, bodyText, hasSep := strings.Cut(rest, "\n---\n")
		if !hasSep || bodyText == "" {
			// Empty file, past-EOF window, or already-collapsed 0-line response:
			// keep untouched so repeated calls remain idempotent.
			return riderPrefix + rest
		}
		hdrLines := strings.Split(strings.TrimSuffix(hdrText, "\n"), "\n")
		isBinary := false
		isPastEOF := false
		totalLines := 0
		coordsOK := false
		for _, line := range hdrLines {
			switch {
			case strings.HasPrefix(line, "lines: "):
				val := strings.TrimPrefix(line, "lines: ")
				if strings.Contains(val, "(binary") {
					isBinary = true
				}
				if strings.Contains(val, "(past EOF)") {
					isPastEOF = true
				}
				_, _, totalLines, coordsOK = parseReadFileLinesHeader(val)
			case strings.HasPrefix(line, "warning: [binary]"):
				isBinary = true
			}
		}
		out := make([]string, 0, len(hdrLines)+1)
		sawBudgetTrunc := false
		for _, line := range hdrLines {
			switch {
			case strings.HasPrefix(line, "lines: "):
				switch {
				case isBinary:
					out = append(out, "lines: 0-0/0 (binary, partial)")
				case coordsOK && totalLines > 0 && !isPastEOF:
					out = append(out, fmt.Sprintf("lines: 0-0/%d (partial)", totalLines))
				default:
					out = append(out, line)
				}
			case strings.HasPrefix(line, "bytes: "):
				if _, orig, ok := strings.Cut(strings.TrimPrefix(line, "bytes: "), "/"); ok {
					out = append(out, "bytes: 0/"+orig)
				} else {
					out = append(out, line)
				}
			case strings.HasPrefix(line, "etag: "),
				strings.HasPrefix(line, "truncated_line: "),
				strings.HasPrefix(line, "warning: [budget_windowed]"),
				strings.HasPrefix(line, "warning: [line_truncated]"),
				strings.HasPrefix(line, "retrieve_full_line: "),
				strings.HasPrefix(line, "next: "):
				// Drop stale ETag, line-truncation metadata, and next: continuation coordinates.
			case strings.HasPrefix(line, "warning: [budget_truncated]"):
				sawBudgetTrunc = true
				out = append(out, line)
			case strings.HasPrefix(line, "physical_evidence: "):
				out = append(out, strings.Replace(line, "same_buffer_as_content=true", "same_buffer_as_content=false", 1))
			default:
				out = append(out, line)
			}
		}
		if !sawBudgetTrunc {
			out = append(out, "warning: [budget_truncated] response body omitted to fit display budget; retry with larger max_bytes or max_bytes:0")
		}
		return riderPrefix + strings.Join(out, "\n") + "\n---\n"
	}
	return riderPrefix
}

// splitTrailingLocalizationContract detaches a trailing `\n\n{"completion":...,"terminal":...}`
// block appended by decorateLocalizationReadResult while leaving ordinary text untouched.
func splitTrailingLocalizationContract(s string) (string, string) {
	idx := strings.LastIndex(s, "\n\n{")
	if idx < 0 {
		return s, ""
	}
	trimmed := strings.TrimSpace(s[idx+2:])
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return s, ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(trimmed), &obj) != nil {
		return s, ""
	}
	if _, hasComp := obj["completion"]; !hasComp {
		return s, ""
	}
	if _, hasTerm := obj["terminal"]; !hasTerm {
		return s, ""
	}
	return s[:idx], s[idx:]
}

// replaceFirstTextContent replaces Content[0] while preserving Content[1:]
// (such as arg-guard, bare-owner, or momentum notes), IsError, Meta, and any
// localization StructuredContent map (keeping StructuredContent["text"] synced
// without duplicating a trailing completion contract). Nil StructuredContent
// remains nil.
func replaceFirstTextContent(res *mcp.CallToolResult, body string) *mcp.CallToolResult {
	if res == nil {
		return mcp.NewToolResultText(body)
	}
	out := *res
	out.Content = append([]mcp.Content(nil), res.Content...)
	if len(out.Content) == 0 {
		out.Content = []mcp.Content{mcp.NewTextContent(body)}
	} else {
		out.Content[0] = mcp.NewTextContent(body)
	}
	if structured, ok := res.StructuredContent.(map[string]any); ok {
		cloned := maps.Clone(structured)
		if _, isStr := cloned["text"].(string); isStr {
			if hasLocalizationContract(res) {
				withoutContract, _ := splitTrailingLocalizationContract(body)
				cloned["text"] = withoutContract
			} else {
				cloned["text"] = body
			}
		}
		out.StructuredContent = cloned
	}
	return &out
}

// decorateTextResultWithWarming preserves line-addressable text responses during
// daemon startup warmup by recording _meta.warming and prepending a compact
// warming: header line instead of JSON-wrapping the multiline text payload.
func decorateTextResultWithWarming(res *mcp.CallToolResult, env warmupEnvelope) *mcp.CallToolResult {
	if res == nil {
		return decorateResultWithWarming(res, env)
	}
	text, ok := singleTextContent(res)
	if !ok || strings.TrimSpace(text) == "" || json.Valid([]byte(strings.TrimSpace(text))) {
		return decorateResultWithWarming(res, env)
	}
	res = mergeResultMeta(res, map[string]any{"warming": env})
	line := fmt.Sprintf("warming: phase=%s percent=%d%% (partial)", sanitizeSingleLine(env.Phase), env.Percent)
	if !strings.HasPrefix(text, line+"\n") {
		res = replaceFirstTextContent(res, line+"\n"+text)
	}
	return res
}

func isFacadeResult(ctx context.Context, res *mcp.CallToolResult, existingCall string) bool {
	if isFacadeCall(ctx) {
		return true
	}
	if res != nil && res.Meta != nil && res.Meta.AdditionalFields["gortex_facade"] != nil {
		return true
	}
	return strings.HasPrefix(existingCall, "read(") || strings.HasPrefix(existingCall, "search(")
}

// trimRenderedTextWithRiders preserves any leading rider lines (view/file/
// relations/derived/warming) on body and trims the underlying rendered
// read_file or search_text payload to avail bytes.
func (s *Server) trimRenderedTextWithRiders(ctx context.Context, req mcp.CallToolRequest, res *mcp.CallToolResult, body string, avail int) (string, bool) {
	if avail <= 0 || len(body) <= avail {
		return body, true
	}
	riderPrefix, rest := splitLeadingRiderPrefix(body)
	if len(riderPrefix) >= avail {
		return "", false
	}
	displayBudget := avail
	if s != nil {
		if eff := s.effectiveToolBudget(ctx, req.Params.Name, req); eff > 0 {
			displayBudget = displayBudgetForNotice(ctx, eff)
		}
	}
	trimmed, ok := s.trimRenderedTextReadOrSearch(ctx, req, res, rest, avail-len(riderPrefix), displayBudget)
	if !ok {
		return "", false
	}
	return riderPrefix + trimmed, true
}

// trimRenderedTextReadOrSearch trims an already-rendered read_file or
// search_text text payload to fit avail bytes while keeping coordinates, next:
// continuation hints, search match rows, and any trailing localization contract
// intact (never injecting trimBudgetMarker into source or match lines).
func (s *Server) trimRenderedTextReadOrSearch(ctx context.Context, req mcp.CallToolRequest, res *mcp.CallToolResult, rest string, avail, displayBudget int) (string, bool) {
	if avail <= 0 {
		return "", false
	}
	if len(rest) <= avail {
		return rest, true
	}
	core := rest
	trailingContract := ""
	if hasLocalizationContract(res) {
		core, trailingContract = splitTrailingLocalizationContract(rest)
	}
	innerAvail := avail - len(trailingContract)
	if innerAvail <= 0 {
		return "", false
	}
	if strings.HasPrefix(core, "path: ") {
		trimmed, ok := s.trimRenderedReadFile(ctx, req, res, core, innerAvail, displayBudget)
		if !ok {
			return "", false
		}
		return trimmed + trailingContract, true
	}
	if strings.HasPrefix(core, "query: ") {
		trimmed, ok := s.trimRenderedSearchText(ctx, req, res, core, innerAvail, displayBudget)
		if !ok {
			return "", false
		}
		return trimmed + trailingContract, true
	}
	return "", false
}

func parseReadFileLinesHeader(val string) (start, end, total int, ok bool) {
	coords := val
	if sp := strings.IndexByte(coords, ' '); sp >= 0 {
		coords = coords[:sp]
	}
	rangePart, totalPart, hasSlash := strings.Cut(coords, "/")
	if !hasSlash {
		return 0, 0, 0, false
	}
	startPart, endPart, hasDash := strings.Cut(rangePart, "-")
	if !hasDash {
		return 0, 0, 0, false
	}
	sVal, err1 := strconv.Atoi(startPart)
	eVal, err2 := strconv.Atoi(endPart)
	tVal, err3 := strconv.Atoi(totalPart)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return sVal, eVal, tVal, true
}

func (s *Server) trimRenderedReadFile(ctx context.Context, req mcp.CallToolRequest, res *mcp.CallToolResult, core string, avail, displayBudget int) (string, bool) {
	hdrText, bodyText, hasSep := strings.Cut(core, "\n---\n")
	if !hasSep {
		return "", false
	}
	hdrLines := strings.Split(hdrText, "\n")
	var (
		relPath           string
		linesVal          string
		origBytes         string
		existingCall      string
		isTransformed     bool
		isBinary          bool
		isPastEOF         bool
		isSingleTruncated bool
		truncOrigBytes    int
		truncDisplay      int
	)
	for _, line := range hdrLines {
		switch {
		case strings.HasPrefix(line, "path: "):
			relPath = strings.TrimPrefix(line, "path: ")
		case strings.HasPrefix(line, "lines: "):
			linesVal = strings.TrimPrefix(line, "lines: ")
			if strings.Contains(linesVal, "(binary") {
				isBinary = true
			}
			if strings.Contains(linesVal, "(past EOF)") {
				isPastEOF = true
			}
			if strings.Contains(linesVal, " truncated)") {
				isSingleTruncated = true
			}
		case strings.HasPrefix(line, "bytes: "):
			if _, orig, ok := strings.Cut(strings.TrimPrefix(line, "bytes: "), "/"); ok {
				origBytes = orig
			}
		case strings.HasPrefix(line, "warning: [binary]"):
			isBinary = true
		case strings.HasPrefix(line, "warning: [compressed]"),
			strings.HasPrefix(line, "warning: [truncated]"),
			strings.HasPrefix(line, "warning: [content_truncated]"):
			isTransformed = true
		case strings.HasPrefix(line, "truncated_line: "):
			isSingleTruncated = true
			// Format: "<L> (<shown>/<orig> bytes; exceeds <budget>-byte display budget)"
			val := strings.TrimPrefix(line, "truncated_line: ")
			if lp := strings.IndexByte(val, '('); lp >= 0 {
				if slash := strings.IndexByte(val[lp+1:], '/'); slash >= 0 {
					afterSlash := val[lp+1+slash+1:]
					if sp := strings.IndexByte(afterSlash, ' '); sp > 0 {
						truncOrigBytes, _ = strconv.Atoi(afterSlash[:sp])
					}
				}
				if exc := strings.Index(val, "exceeds "); exc >= 0 {
					afterExc := val[exc+len("exceeds "):]
					if dash := strings.IndexByte(afterExc, '-'); dash > 0 {
						truncDisplay, _ = strconv.Atoi(afterExc[:dash])
					}
				}
			}
		case strings.HasPrefix(line, "next: "):
			if existingCall == "" {
				existingCall = strings.TrimPrefix(line, "next: ")
			}
		case strings.HasPrefix(line, "retrieve_full_line: "):
			existingCall = strings.TrimPrefix(line, "retrieve_full_line: ")
		case strings.HasPrefix(line, "retrieve_full: "):
			if existingCall == "" {
				existingCall = strings.TrimPrefix(line, "retrieve_full: ")
			}
		}
	}
	if displayBudget <= 0 {
		displayBudget = truncDisplay
	}
	startLine, endLine, totalLines, coordsOK := parseReadFileLinesHeader(linesVal)
	facade := isFacadeResult(ctx, res, existingCall)
	allowSecrets := strings.Contains(existingCall, "allow_secrets:true") || (req.Params.Name == "read_file" && req.GetBool("allow_secrets", false))
	explicitText := (s != nil && s.explicitTextFormatOverride(ctx, req)) || strings.Contains(existingCall, `format:"text"`)
	viewSel := explicitRequestViewSelector(ctx)
	reqLimit := 0
	reqEnd := 0
	if req.Params.Name == "read_file" {
		if lim := req.GetInt("limit", 0); lim > 0 {
			reqLimit = lim
			reqStart := max(1, req.GetInt("offset", 0))
			reqEnd = reqStart + lim - 1
			if totalLines > 0 && reqEnd > totalLines {
				reqEnd = totalLines
			}
		}
	}
	lateNextLimit := func(curEnd int) int {
		if reqLimit > 0 {
			if curEnd < reqEnd {
				return reqEnd - curEnd
			}
			return reqLimit
		}
		return 0
	}
	makeLateCall := func(offset, limit int, disableBudget bool) string {
		return formatReadFileCall(readFileCallOptions{
			facade:        facade,
			path:          relPath,
			offset:        offset,
			limit:         limit,
			disableBudget: disableBudget,
			allowSecrets:  allowSecrets,
			explicitText:  explicitText,
			viewSelector:  viewSel,
		})
	}

	rebuildHeader := func(newLinesVal string, newBytesShown int, flipSameBuffer bool, budgetWinEnd int, newTruncLine, newLineOm, newRetrieveFullLine, newNext string) string {
		out := make([]string, 0, len(hdrLines)+4)
		sawBudgetWinOm := false
		sawLineTruncOm := false
		sawTruncLine := false
		sawRetrieveFullLine := false
		sawNext := false
		for _, line := range hdrLines {
			switch {
			case strings.HasPrefix(line, "lines: "):
				if newLinesVal != "" {
					out = append(out, "lines: "+newLinesVal)
				} else {
					out = append(out, line)
				}
			case strings.HasPrefix(line, "bytes: "):
				if origBytes != "" {
					out = append(out, fmt.Sprintf("bytes: %d/%s", newBytesShown, origBytes))
				} else {
					out = append(out, line)
				}
			case strings.HasPrefix(line, "etag: "):
				// Drop stale ETag after late trimming so a later if_none_match
				// retry cannot return a false not_modified: true for dropped lines.
			case strings.HasPrefix(line, "physical_evidence: "):
				if flipSameBuffer {
					line = strings.Replace(line, "same_buffer_as_content=true", "same_buffer_as_content=false", 1)
				}
				out = append(out, line)
			case strings.HasPrefix(line, "truncated_line: "):
				if newTruncLine != "" {
					out = append(out, "truncated_line: "+newTruncLine)
					sawTruncLine = true
				}
			case strings.HasPrefix(line, "warning: [budget_windowed]"):
				if budgetWinEnd > 0 {
					out = append(out, fmt.Sprintf("warning: [budget_windowed] response bounded to %d-byte display budget (lines %d-%d of %d); follow next call or pass max_bytes:0", displayBudget, startLine, budgetWinEnd, totalLines))
					sawBudgetWinOm = true
				}
			case strings.HasPrefix(line, "warning: [line_truncated]"):
				if newLineOm != "" {
					out = append(out, "warning: [line_truncated] "+newLineOm)
					sawLineTruncOm = true
				}
			case strings.HasPrefix(line, "retrieve_full_line: "):
				if newRetrieveFullLine != "" {
					out = append(out, "retrieve_full_line: "+newRetrieveFullLine)
					sawRetrieveFullLine = true
				}
			case strings.HasPrefix(line, "next: "):
				if newNext != "" {
					out = append(out, "next: "+newNext)
					sawNext = true
				}
			default:
				out = append(out, line)
			}
		}
		if newTruncLine != "" && !sawTruncLine {
			out = append(out, "truncated_line: "+newTruncLine)
		}
		if budgetWinEnd > 0 && !sawBudgetWinOm {
			out = append(out, fmt.Sprintf("warning: [budget_windowed] response bounded to %d-byte display budget (lines %d-%d of %d); follow next call or pass max_bytes:0", displayBudget, startLine, budgetWinEnd, totalLines))
		}
		if newLineOm != "" && !sawLineTruncOm {
			out = append(out, "warning: [line_truncated] "+newLineOm)
		}
		if newRetrieveFullLine != "" && !sawRetrieveFullLine {
			out = append(out, "retrieve_full_line: "+newRetrieveFullLine)
		}
		if newNext != "" && !sawNext {
			out = append(out, "next: "+newNext)
		}
		return strings.Join(out, "\n")
	}

	// Normal multi-line source window: drop complete trailing lines and rewrite coordinates + next:.
	if !isBinary && !isPastEOF && !isTransformed && !isSingleTruncated && coordsOK && startLine > 0 && endLine >= startLine && totalLines >= endLine {
		bodyHasTrailingNL := strings.HasSuffix(bodyText, "\n")
		lines := strings.Split(bodyText, "\n")
		if bodyHasTrailingNL && len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) == 0 {
			return "", false
		}
		prefixBytes := make([]int, len(lines)+1)
		for i, l := range lines {
			prefixBytes[i+1] = prefixBytes[i] + len(l)
		}
		bestK := 0
		lo, hi := 1, len(lines)-1
		for lo <= hi {
			mid := lo + (hi-lo)/2
			newEnd := startLine + mid - 1
			// Every trimmed window ends strictly before totalLines, so keeping the
			// trailing '\n' preserves CRLF endings and exact direct concatenation.
			blen := prefixBytes[mid] + mid
			newLinesVal := fmt.Sprintf("%d-%d/%d (partial)", startLine, newEnd, totalLines)
			newNext := makeLateCall(newEnd+1, lateNextLimit(newEnd), false)
			hdr := rebuildHeader(newLinesVal, blen, true, newEnd, "", "", "", newNext)
			if len(hdr)+len("\n---\n")+blen <= avail {
				bestK = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		if bestK >= 1 {
			newEnd := startLine + bestK - 1
			keptBody := strings.Join(lines[:bestK], "\n") + "\n"
			newLinesVal := fmt.Sprintf("%d-%d/%d (partial)", startLine, newEnd, totalLines)
			newNext := makeLateCall(newEnd+1, lateNextLimit(newEnd), false)
			hdr := rebuildHeader(newLinesVal, len(keptBody), true, newEnd, "", "", "", newNext)
			return hdr + "\n---\n" + keptBody, true
		}

		// Even line 1 alone does not fit avail: degrade cleanly to single-line truncation.
		lineNum := startLine
		origLineBytes := len(lines[0])
		retrieveFullLine := makeLateCall(lineNum, 1, true)
		newNext := ""
		followHint := "follow retrieve_full_line"
		if lineNum < totalLines && (reqLimit <= 0 || lineNum < reqEnd) {
			newNext = makeLateCall(lineNum+1, lateNextLimit(lineNum), false)
			followHint = "follow retrieve_full_line or next"
		}
		newLinesVal := fmt.Sprintf("%d-%d/%d (line %d truncated)", lineNum, lineNum, totalLines, lineNum)
		shown := origLineBytes
		var prefix []byte
		var hdr string
		for iter := 0; iter < 2; iter++ {
			truncLine := fmt.Sprintf("%d (%d/%d bytes; exceeds %d-byte display budget)", lineNum, shown, origLineBytes, displayBudget)
			lineOm := fmt.Sprintf("line %d is %d bytes (exceeds %d-byte display budget); returned %d bytes — %s", lineNum, origLineBytes, displayBudget, shown, followHint)
			hdr = rebuildHeader(newLinesVal, shown, true, 0, truncLine, lineOm, retrieveFullLine, newNext)
			rem := avail - len(hdr) - len("\n---\n")
			if rem <= 0 {
				prefix = nil
				truncLine = fmt.Sprintf("%d (0/%d bytes; exceeds %d-byte display budget)", lineNum, origLineBytes, displayBudget)
				lineOm = fmt.Sprintf("line %d is %d bytes (exceeds %d-byte display budget); returned 0 bytes — %s", lineNum, origLineBytes, displayBudget, followHint)
				hdr = rebuildHeader(newLinesVal, 0, true, 0, truncLine, lineOm, retrieveFullLine, newNext)
				break
			}
			prefix, _ = capReadFileContent([]byte(lines[0]), rem, false)
			shown = len(prefix)
			truncLine = fmt.Sprintf("%d (%d/%d bytes; exceeds %d-byte display budget)", lineNum, shown, origLineBytes, displayBudget)
			lineOm = fmt.Sprintf("line %d is %d bytes (exceeds %d-byte display budget); returned %d bytes — %s", lineNum, origLineBytes, displayBudget, shown, followHint)
			hdr = rebuildHeader(newLinesVal, shown, true, 0, truncLine, lineOm, retrieveFullLine, newNext)
			if len(hdr)+len("\n---\n")+shown <= avail {
				break
			}
		}
		if len(hdr)+len("\n---\n")+len(prefix) > avail {
			return "", false
		}
		return hdr + "\n---\n" + string(prefix), true
	}

	// Single-line truncated header: shrink UTF-8 prefix cleanly without trimBudgetMarker.
	if isSingleTruncated && coordsOK {
		origLineBytes := truncOrigBytes
		if origLineBytes <= 0 {
			origLineBytes = len(bodyText)
		}
		retrieveFullLine := makeLateCall(startLine, 1, true)
		newNext := ""
		followHint := "follow retrieve_full_line"
		if startLine < totalLines && (reqLimit <= 0 || startLine < reqEnd) {
			newNext = makeLateCall(startLine+1, lateNextLimit(startLine), false)
			followHint = "follow retrieve_full_line or next"
		}
		shown := len(bodyText)
		var prefix []byte
		var hdr string
		for iter := 0; iter < 2; iter++ {
			truncLine := fmt.Sprintf("%d (%d/%d bytes; exceeds %d-byte display budget)", startLine, shown, origLineBytes, displayBudget)
			lineOm := fmt.Sprintf("line %d is %d bytes (exceeds %d-byte display budget); returned %d bytes — %s", startLine, origLineBytes, displayBudget, shown, followHint)
			hdr = rebuildHeader(linesVal, shown, true, 0, truncLine, lineOm, retrieveFullLine, newNext)
			rem := avail - len(hdr) - len("\n---\n")
			if rem <= 0 {
				prefix = nil
				truncLine = fmt.Sprintf("%d (0/%d bytes; exceeds %d-byte display budget)", startLine, origLineBytes, displayBudget)
				lineOm = fmt.Sprintf("line %d is %d bytes (exceeds %d-byte display budget); returned 0 bytes — %s", startLine, origLineBytes, displayBudget, followHint)
				hdr = rebuildHeader(linesVal, 0, true, 0, truncLine, lineOm, retrieveFullLine, newNext)
				break
			}
			prefix, _ = capReadFileContent([]byte(bodyText), rem, false)
			shown = len(prefix)
			truncLine = fmt.Sprintf("%d (%d/%d bytes; exceeds %d-byte display budget)", startLine, shown, origLineBytes, displayBudget)
			lineOm = fmt.Sprintf("line %d is %d bytes (exceeds %d-byte display budget); returned %d bytes — %s", startLine, origLineBytes, displayBudget, shown, followHint)
			hdr = rebuildHeader(linesVal, shown, true, 0, truncLine, lineOm, retrieveFullLine, newNext)
			if len(hdr)+len("\n---\n")+shown <= avail {
				break
			}
		}
		if len(hdr)+len("\n---\n")+len(prefix) > avail {
			return "", false
		}
		return hdr + "\n---\n" + string(prefix), true
	}

	// Binary or transformed payload: cap body cleanly and update bytes: without trimBudgetMarker.
	if isBinary {
		shown := len(bodyText)
		var capped string
		var hdr string
		for iter := 0; iter < 2; iter++ {
			hdr = rebuildHeader("0-0/0 (binary, partial)", shown, true, 0, "", "", "", "")
			rem := avail - len(hdr) - len("\n---\n")
			if rem <= 0 {
				capped = ""
				hdr = rebuildHeader("0-0/0 (binary, partial)", 0, true, 0, "", "", "", "")
				break
			}
			if rem > len(bodyText) {
				rem = len(bodyText)
			}
			capped = bodyText[:rem]
			shown = len(capped)
			hdr = rebuildHeader("0-0/0 (binary, partial)", shown, true, 0, "", "", "", "")
			if len(hdr)+len("\n---\n")+shown <= avail {
				break
			}
		}
		if len(hdr)+len("\n---\n")+len(capped) > avail {
			return "", false
		}
		return hdr + "\n---\n" + capped, true
	}

	if isTransformed {
		bodyHasTrailingNL := strings.HasSuffix(bodyText, "\n")
		lines := strings.Split(bodyText, "\n")
		if bodyHasTrailingNL && len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		for k := len(lines) - 1; k >= 1; k-- {
			candidateBody := strings.Join(lines[:k], "\n") + "\n"
			newLinesVal := linesVal
			if coordsOK && !strings.Contains(linesVal, "compressed") {
				newLinesVal = fmt.Sprintf("%d-%d/%d (partial)", startLine, startLine+k-1, totalLines)
			}
			hdr := rebuildHeader(newLinesVal, len(candidateBody), true, 0, "", "", "", "")
			if len(hdr)+len("\n---\n")+len(candidateBody) <= avail {
				return hdr + "\n---\n" + candidateBody, true
			}
		}
		if len(lines) > 0 {
			newLinesVal := linesVal
			if coordsOK && !strings.Contains(linesVal, "compressed") {
				newLinesVal = fmt.Sprintf("%d-%d/%d (partial)", startLine, startLine, totalLines)
			}
			hdr := rebuildHeader(newLinesVal, len(lines[0]), true, 0, "", "", "", "")
			rem := avail - len(hdr) - len("\n---\n")
			if rem > 0 {
				prefix, _ := capReadFileContent([]byte(lines[0]), rem, false)
				hdr = rebuildHeader(newLinesVal, len(prefix), true, 0, "", "", "", "")
				if len(hdr)+len("\n---\n")+len(prefix) <= avail {
					return hdr + "\n---\n" + string(prefix), true
				}
			}
		}
	}
	return "", false
}

func (s *Server) trimRenderedSearchText(ctx context.Context, req mcp.CallToolRequest, res *mcp.CallToolResult, core string, avail, displayBudget int) (string, bool) {
	hdrText, bodyText, hasSep := strings.Cut(core, "\n---\n")
	if !hasSep {
		return "", false
	}
	hdrLines := strings.Split(hdrText, "\n")
	var matchesVal string
	for _, line := range hdrLines {
		if strings.HasPrefix(line, "matches: ") {
			matchesVal = strings.TrimPrefix(line, "matches: ")
			break
		}
	}

	bodyTrimmed := strings.TrimSuffix(bodyText, "\n")
	var rows []string
	if bodyTrimmed != "" {
		rows = strings.Split(bodyTrimmed, "\n")
	}

	// Parse original total count, match-limit state, and max_tokens from matches: line.
	totalMatches := len(rows)
	limitTruncated := strings.Contains(matchesVal, "truncated by match ")
	limitClause := ""
	maxTokensClause := ""
	countToken := matchesVal
	if sp := strings.IndexByte(countToken, ' '); sp >= 0 {
		countToken = countToken[:sp]
	}
	if _, rhs, hasSlash := strings.Cut(countToken, "/"); hasSlash {
		rhs = strings.TrimSuffix(rhs, "+")
		if n, err := strconv.Atoi(rhs); err == nil && n > totalMatches {
			totalMatches = n
		}
	} else if n, err := strconv.Atoi(countToken); err == nil && n > totalMatches {
		totalMatches = n
	}
	if idx := strings.Index(matchesVal, "truncated by match "); idx >= 0 {
		rest := matchesVal[idx+len("truncated by match "):]
		end := len(rest)
		for _, stop := range []string{";", " and ", " —", ")"} {
			if p := strings.Index(rest, stop); p >= 0 && p < end {
				end = p
			}
		}
		limitClause = strings.TrimSpace(rest[:end])
	}
	if idx := strings.Index(matchesVal, "max_tokens="); idx >= 0 {
		rest := matchesVal[idx:]
		end := len(rest)
		for _, stop := range []string{";", " ", ")"} {
			if p := strings.Index(rest, stop); p >= 0 && p < end {
				end = p
			}
		}
		maxTokensClause = " " + strings.TrimSpace(rest[:end])
	}

	headerLineTruncated := strings.Contains(matchesVal, "matching line truncated")
	row0AlreadyTruncated := len(rows) == 1 && headerLineTruncated
	existingCall := ""
	if headerLineTruncated && len(rows) > 0 {
		for _, r := range rows {
			if _, call := stripSearchRowTruncatedSuffix(r); call != "" {
				existingCall = call
				break
			}
		}
	}
	facade := isFacadeResult(ctx, res, existingCall)
	explicitText := (s != nil && s.explicitTextFormatOverride(ctx, req)) || strings.Contains(existingCall, `format:"text"`)
	viewSel := explicitRequestViewSelector(ctx)
	pathHint := "path, repo, project, or scope"
	budgetHint := "limit / max_bytes"
	zeroBudgetHint := "max_bytes:0"
	if facade {
		pathHint = "options.path, repo, project, or scope"
		budgetHint = "options.limit / output.max_bytes"
		zeroBudgetHint = "output.max_bytes:0"
	}
	budgetClause := fmt.Sprintf("byte budget=%d%s", displayBudget, maxTokensClause)

	rewriteHeader := func(shown int, lineTruncated bool) string {
		var matchesLine string
		omitted := totalMatches - shown
		switch {
		case limitTruncated && limitClause != "":
			if lineTruncated {
				matchesLine = fmt.Sprintf("matches: %d/%d+ (truncated by match %s and %s; matching line truncated — narrow with %s, or adjust %s)",
					shown, totalMatches, limitClause, budgetClause, pathHint, budgetHint)
			} else {
				matchesLine = fmt.Sprintf("matches: %d/%d+ (truncated by match %s and %s — narrow with %s, or adjust %s)",
					shown, totalMatches, limitClause, budgetClause, pathHint, budgetHint)
			}
		case lineTruncated && omitted > 0:
			matchesLine = fmt.Sprintf("matches: %d/%d (truncated by %s; matching line truncated; %d more matches omitted — narrow with %s, or adjust %s)",
				shown, totalMatches, budgetClause, omitted, pathHint, budgetHint)
		case lineTruncated || omitted <= 0:
			matchesLine = fmt.Sprintf("matches: %d/%d (truncated by %s; matching line truncated — pass %s or inspect line directly)",
				shown, totalMatches, budgetClause, zeroBudgetHint)
		default:
			matchesLine = fmt.Sprintf("matches: %d/%d (truncated by %s; %d more matches omitted — narrow with %s, or adjust %s)",
				shown, totalMatches, budgetClause, omitted, pathHint, budgetHint)
		}
		out := make([]string, len(hdrLines))
		for i, line := range hdrLines {
			if strings.HasPrefix(line, "matches: ") {
				out[i] = matchesLine
			} else {
				out[i] = line
			}
		}
		return strings.Join(out, "\n")
	}

	prefixBytes := make([]int, len(rows)+1)
	truncatedPrefix := make([]int, len(rows)+1)
	for i, r := range rows {
		prefixBytes[i+1] = prefixBytes[i] + len(r) + 1
		truncatedPrefix[i+1] = truncatedPrefix[i]
		if headerLineTruncated {
			if _, call := stripSearchRowTruncatedSuffix(r); call != "" {
				truncatedPrefix[i+1]++
			}
		}
	}

	bestK := 0
	if !row0AlreadyTruncated {
		lo, hi := 1, len(rows)
		for lo <= hi {
			mid := lo + (hi-lo)/2
			hdr := rewriteHeader(mid, truncatedPrefix[mid] > 0)
			if len(hdr)+len("\n---\n")+prefixBytes[mid] <= avail {
				bestK = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
	}
	if bestK >= 1 {
		hdr := rewriteHeader(bestK, truncatedPrefix[bestK] > 0)
		var out strings.Builder
		out.Grow(len(hdr) + len("\n---\n") + prefixBytes[bestK])
		out.WriteString(hdr)
		out.WriteString("\n---\n")
		for _, r := range rows[:bestK] {
			out.WriteString(r)
			out.WriteByte('\n')
		}
		return out.String(), true
	}

	if len(rows) > 0 {
		hdr := rewriteHeader(1, true)
		maxRowBytes := avail - len(hdr) - len("\n---\n") - 1
		if path, lineNum, ok := parseSearchRowPathAndLine(rows[0]); ok {
			if row0, fits := formatTruncatedSearchRow(rows[0], path, lineNum, maxRowBytes, facade, explicitText, truncatedPrefix[1] > 0, viewSel); fits {
				return hdr + "\n---\n" + row0 + "\n", true
			}
		}
	}
	hdr0 := rewriteHeader(0, false) + "\n"
	if len(hdr0) <= avail {
		return hdr0, true
	}
	return "", false
}
