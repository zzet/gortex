# Claude Code plugin eval

Measures whether the plugin's skill descriptions and hooks lead Claude to use
Gortex. The runner is [`claude plugin eval`](https://code.claude.com/docs/en/plugin-evals);
this directory holds the cases, the fixture and a small command that sets the
run up and prints the result.

## Running

Needs Claude Code 2.1.299 or later, signed in, plus Git 2.31 and Bash (WSL2 on
Windows).

```sh
# Free: builds the plugin and the fixture, then starts the SessionStart hook and
# the MCP server as a session does. The hook must report a ready graph and the
# server must name the callers of quote_total. Stops before the first model call.
make claude-plugin-eval-check

# Paid: one case, one run, no baseline. Do this first on a new machine.
make claude-plugin-eval PLUGIN_EVAL_RUNS=1 PLUGIN_EVAL_MAX_COST=1 \
  PLUGIN_EVAL_ARGS="--case impact-before-rename --ablation none"

# Paid: the whole suite.
make claude-plugin-eval
```

**Cost.** The whole suite is 4 cases × 3 runs × 2 arms = 24 agent runs on your
own plan or API key. No grader calls a judge model. `PLUGIN_EVAL_MAX_COST`
(default 10, in US dollars at list price) stops new runs from starting; a run
already under way finishes, so the total can pass it by one run. A full run with
Sonnet 5.6 came to $1.19.

The model is pinned with `PLUGIN_EVAL_MODEL`, so that a new default model is not
mistaken for a plugin change. `PLUGIN_EVAL_ARGS` goes to `claude plugin eval`
as is.

The command generates the plugin into a temporary directory and adds the cases
there. `claude-plugin/`, which a release publishes, is not touched. Reports go
to `bench/results/plugin-eval/<time>/` and are not uploaded.

The run passes `--trust-plugin`, `--scaffold` and `--allow-real-servers`: hooks,
the MCP server and `evals/fixture.sh` run as you, outside Claude's sandbox. All
three come from your checkout, so review a branch before you run the suite on it.

## Cases

| Case | Request | Graders |
|------|---------|---------|
| `explains-a-flow` | How does checkout work? | `explore` called; at most 2 `Read` and 2 `Grep` calls; the call path is right |
| `impact-before-rename` | What breaks if I rename `quote_total`? | the `impact` skill fired; exactly the three real callers are named |
| `small-edit` | Change one constant | `edit` called; the file holds the new value |
| `unrelated-request` | Write a birthday message | control: no skill, no `explore`, no `search` |

The first three switch off the `Agent` tool, so that the work stays in the
session the graders read.

## Reading the result

The command ends with its own table:

- **WITH** is the mean share of graders passed with the plugin, **W/OUT** the
  same without it.
- **pass** or **FAIL** compares WITH with the threshold, 0.8. A grader that
  fails in every run always takes its case below that.
- **not scored** means a run ended on an error, such as a rate limit, the turn
  limit or a fixture that did not build. Fix the cause and run again.
- **not scored: setup** means Gortex was not usable in a run: its trace does not
  show the SessionStart hook reporting a ready graph that tracks the fixture, or
  a graph call failed because the daemon or the repository was missing. The
  hooks stand down then, so the run says nothing about the plugin's wording.

Claude Code prints its own table first. It scores both kinds of run, so go by
the last table.

The command exits non-zero unless every case passed. For the grader that
failed, see the progress lines above the table or `report.html`.

To read the traces, the command runs with `--keep-temp` and deletes the run
directories afterwards. Add `--keep-temp` to `PLUGIN_EVAL_ARGS` to keep them. An
interrupted run can leave some behind as `/tmp/e-*`.

## First result

25 December 2026, Claude Code 2.1.358, Sonnet 5.6, plugin 0.64.14, macOS. All 24
runs were scored.

| Case | WITH | W/OUT | Result |
|------|------|-------|--------|
| `explains-a-flow` | 1.00 | 0.50 | pass |
| `impact-before-rename` | 0.50 | 0.50 | **FAIL** |
| `small-edit` | 1.00 | 0.50 | pass |
| `unrelated-request` | 1.00 | 1.00 | pass |

`impact-before-rename` failed on one grader: the session listed the `impact`
skill, but Claude called `explore` and `search` (once also `relations`) instead
in all three runs. It still named all three callers.

## What it does not prove

- **Most of DELTA is routing, not better answers.** "Skill fired", "`explore`
  called" and "`edit` called" cannot pass without the plugin, so the plugin
  always starts ahead. They count on purpose: Claude Code leaves Skill graders
  out of a two-arm score by default, and a broken description would then change
  nothing.
- **Most other graders only guard against harm.** Without the plugin, Claude passed
  `names-the-path`, `names-every-caller`, `file-changed`, `few-greps` and every
  `unrelated-request` grader in all three runs. On a fixture this small they can
  show that the plugin makes things worse, not that it makes them better.
- **`few-reads` is the exception.** Without the plugin, Claude read 4 files to
  explain the flow; with it, none. It counts calls, so a `Read` the hook refuses
  may count too.
- Three runs are few. Repeat a surprising result before acting on it.
- One small Python fixture says nothing about large repositories, other
  languages, a busy daemon or other agents.

## Tests without a model

`go test ./bench/plugin-eval` runs in CI. It generates the plugin and checks
that every skill and tool a grader names exists there, that each case uses only
documented keys, that the fixture's callers are the hand-worked ones when
Gortex indexes it, that each regex accepts a right answer and refuses wrong
ones, and that a run without a working graph is never scored. `testdata/` holds
two shortened traces of real runs that had none. If you rename a skill or a
tool, it fails until the grader follows.

It cannot tell whether a description still triggers its skill. Only a paid run
does.
