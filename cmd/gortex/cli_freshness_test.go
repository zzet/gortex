package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestCLIRequireFreshPrintsLineAndExits(t *testing.T) {
	prior := cliRequireFresh
	cliRequireFresh = true
	t.Cleanup(func() { cliRequireFresh = prior })
	for _, nested := range []bool{false, true} {
		var stderr bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetErr(&stderr)
		body := []byte(`{"freshness_scope":"relations","graph_freshness":"pending","pending_file_count":2}`)
		if nested {
			body = append(append([]byte(`{"freshness":`), body...), '}')
		}
		err := checkCLIFreshness(cmd, body, nil)
		var exit *exitCodeError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 4, exit.ExitCode())
		require.Equal(t, "relations: pending (2 files)\n", stderr.String())
	}
	var stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&stderr)
	err := checkCLIFreshness(cmd, nil, errors.New("require_fresh: relations: failed (1 files) after waiting 25 ms"))
	var exit *exitCodeError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 4, exit.ExitCode())
	require.Equal(t, "relations: failed (1 files)\n", stderr.String())
	require.Equal(t, true, applyCLIRequireFresh(nil)["require_fresh"])
}

func TestCLIRequireFreshHonorsStructuredFileDrift(t *testing.T) {
	prior := cliRequireFresh
	cliRequireFresh = true
	t.Cleanup(func() { cliRequireFresh = prior })
	for name, test := range map[string]struct {
		body string
		line string
	}{
		"stale":   {`{"freshness":{"stale":true}}`, "file: pending (1 files)\n"},
		"missing": {`{"freshness":{"missing":true}}`, "file: pending (1 files)\n"},
		"frozen":  {`{"freshness":{"index_frozen":true}}`, "file: pending (1 files)\n"},
		"list":    {`{"freshness":{"stale_files":[{"file":"a.go"}],"missing_files":[{"file":"b.go"}]}}`, "file: pending (2 files)\n"},
	} {
		t.Run(name, func(t *testing.T) {
			var stderr bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetErr(&stderr)
			err := checkCLIFreshness(cmd, []byte(test.body), nil)
			var exit *exitCodeError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, 4, exit.ExitCode())
			require.Equal(t, test.line, stderr.String())
		})
	}
}

// A nested freshness rider carrying only selection metadata (exactness,
// the resolved view, the wait outcome) must not discard a pending or
// failed verdict carried at the top level — the change.contract and
// preview answers pair exactly those shapes on a wait timeout. And the
// conservative converse: a non-fresh nested verdict wins over a fresh
// top level, and a failed verdict in either map beats a pending one.
func TestCLIRequireFreshReadsTopAndNestedTogether(t *testing.T) {
	prior := cliRequireFresh
	cliRequireFresh = true
	t.Cleanup(func() { cliRequireFresh = prior })
	for name, test := range map[string]struct {
		body string
		line string
	}{
		"top pending under selection-only nested": {
			`{"graph_freshness":"pending","freshness_scope":"relations","pending_file_count":3,"freshness":{"exact":true,"actual_view":"base:g1","fresh":false,"fresh_reason":"deadline_exceeded","waited_ms":250}}`,
			"relations: pending (3 files)\n",
		},
		"nested pending under fresh top": {
			`{"graph_freshness":"fresh","freshness":{"graph_freshness":"pending","freshness_scope":"derived","pending_file_count":1}}`,
			"derived: pending (1 files)\n",
		},
		"nested failed beats top pending": {
			`{"graph_freshness":"pending","freshness_scope":"relations","pending_file_count":2,"freshness":{"graph_freshness":"failed","freshness_scope":"relations","pending_file_count":1}}`,
			"relations: failed (1 files)\n",
		},
		"selection-only nested with no top verdict": {
			`{"freshness":{"exact":true,"actual_view":"base:g1"}}`,
			"",
		},
	} {
		t.Run(name, func(t *testing.T) {
			var stderr bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetErr(&stderr)
			err := checkCLIFreshness(cmd, []byte(test.body), nil)
			if test.line == "" {
				require.NoError(t, err)
			} else {
				var exit *exitCodeError
				require.ErrorAs(t, err, &exit)
				require.Equal(t, 4, exit.ExitCode())
			}
			require.Equal(t, test.line, stderr.String())
		})
	}
}

// relayErrorFrame renders one ModeMCP tools/call error result frame the
// way extractToolResult receives it: the refusal's plain public text,
// optionally with additive _meta.freshness evidence beside it.
func relayErrorFrame(t *testing.T, text, meta string) []byte {
	t.Helper()
	quoted, err := json.Marshal(text)
	require.NoError(t, err)
	frame := `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":` + string(quoted) + `}],"isError":true`
	if meta != "" {
		frame += `,"_meta":` + meta
	}
	return []byte(frame + `}}`)
}

const strictDeadlineText = "view_building: the selected checkout view did not reach the current working copy before wait_deadline 2027-01-01T00:00:00Z (waited 250ms); require_exact refused the stale route and no fallback was served"
const strictPublicationText = "view_building: the selected checkout view is not current (fresh_reason \"publication_failed\" after 250ms); require_fresh asked for the working copy and require_exact refused the stale route, so no fallback was served"

// The strict require_exact + require_fresh refusals keep their public
// text and code; exactly two additive _meta.freshness evidence pairs
// classify to exit 4 — pending+deadline_exceeded and
// failed+publication_failed — with the wait's own deadline/elapsed
// preserved in the diagnostic. Mismatched pairs, any other reason, and
// the same prose arriving without meta (a transport that drops _meta)
// keep the ordinary error: accidental classification would exit 4 for
// refusals that never promised a fresh tier.
func TestCLIRequireFreshStrictRefusalMetaEvidence(t *testing.T) {
	prior := cliRequireFresh
	cliRequireFresh = true
	t.Cleanup(func() { cliRequireFresh = prior })
	for name, test := range map[string]struct {
		text string
		meta string
		line string
	}{
		"deadline with wait details": {
			strictDeadlineText,
			`{"freshness":{"graph_freshness":"pending","fresh_reason":"deadline_exceeded","wait_deadline":"2027-01-01T00:00:00Z","waited_ms":250}}`,
			"pending: deadline_exceeded (wait_deadline 2027-01-01T00:00:00Z, waited 250ms)\n",
		},
		"deadline without wait_deadline": {
			strictDeadlineText,
			`{"freshness":{"graph_freshness":"pending","fresh_reason":"deadline_exceeded","waited_ms":250}}`,
			"pending: deadline_exceeded (waited 250ms)\n",
		},
		"publication": {
			strictPublicationText,
			`{"freshness":{"graph_freshness":"failed","fresh_reason":"publication_failed","waited_ms":250}}`,
			"failed: publication_failed (waited 250ms)\n",
		},
		"mismatched pending publication": {
			strictPublicationText,
			`{"freshness":{"graph_freshness":"pending","fresh_reason":"publication_failed","waited_ms":250}}`,
			"",
		},
		"mismatched failed deadline": {
			strictDeadlineText,
			`{"freshness":{"graph_freshness":"failed","fresh_reason":"deadline_exceeded","waited_ms":250}}`,
			"",
		},
		"other reason": {
			strictDeadlineText,
			`{"freshness":{"graph_freshness":"pending","fresh_reason":"interrupted","waited_ms":250}}`,
			"",
		},
		"fresh graph with deadline reason": {
			strictDeadlineText,
			`{"freshness":{"graph_freshness":"fresh","fresh_reason":"deadline_exceeded"}}`,
			"",
		},
		"deadline prose without meta": {
			strictDeadlineText,
			"",
			"",
		},
		"publication prose without meta": {
			strictPublicationText,
			"",
			"",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, relayErr := extractToolResult(relayErrorFrame(t, test.text, test.meta))
			require.Error(t, relayErr)
			require.Equal(t, test.text, relayErr.Error(),
				"the relay keeps the refusal's public text verbatim")
			var stderr bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetErr(&stderr)
			err := checkCLIFreshness(cmd, nil, relayErr)
			require.Equal(t, test.line, stderr.String())
			if test.line == "" {
				require.Equal(t, test.text, err.Error(),
					"an unclassified refusal keeps its ordinary error")
				var exit *exitCodeError
				require.False(t, errors.As(err, &exit),
					"an unclassified refusal must not carry exit code 4")
			} else {
				var exit *exitCodeError
				require.ErrorAs(t, err, &exit)
				require.Equal(t, 4, exit.ExitCode())
			}
		})
	}

	// Without --require-fresh the same evidence is only a diagnostic:
	// the line prints, the caller's error stands with its text intact.
	cliRequireFresh = false
	var stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetErr(&stderr)
	_, relayErr := extractToolResult(relayErrorFrame(t, strictDeadlineText,
		`{"freshness":{"graph_freshness":"pending","fresh_reason":"deadline_exceeded","wait_deadline":"2027-01-01T00:00:00Z","waited_ms":250}}`))
	err := checkCLIFreshness(cmd, nil, relayErr)
	require.Equal(t, strictDeadlineText, err.Error())
	var exit *exitCodeError
	require.False(t, errors.As(err, &exit))
	require.Equal(t, "pending: deadline_exceeded (wait_deadline 2027-01-01T00:00:00Z, waited 250ms)\n", stderr.String())
}
