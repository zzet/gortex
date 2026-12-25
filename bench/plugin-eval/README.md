# Claude Code plugin eval

Measures whether the plugin's skill descriptions and hooks lead Claude to use
Gortex. The runner is [`claude plugin eval`](https://code.claude.com/docs/en/plugin-evals);
this directory holds the cases, the fixture and a small command that sets the
run up and prints the result.

## Running

Needs Claude Code 2.1.299 or later, signed in, plus Git 2.31 and Bash (WSL2 on
Windows).

```sh
# Free: builds the plugin, validates it, indexes the fixture and asks the real
# server for the callers of quote_total. Stops before the first model call.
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
already under way finishes, so the total can pass it by one run. The cost of a
full run has not been measured yet.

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
  limit or a fixture that did not build. Claude Code's own table can give such
  runs a 0; here they never count as a plugin failure. Fix the cause and run
  again.

The command exits non-zero unless every case passed. For the grader that
failed, see the progress lines above the table or `report.html`.

## What it does not prove

- **DELTA is not answer quality alone.** "Skill fired", "`explore` called" and
  "`edit` called" cannot pass without the plugin, so the plugin always starts
  ahead. To judge answers, compare `names-every-caller`, `names-the-path` and
  `file-changed` between the arms in the report. The other graders count on
  purpose: Claude Code leaves Skill graders out of a two-arm score by default,
  and a broken description would then change nothing.
- Three runs are few. Repeat a surprising result before acting on it.
- One small Python fixture says nothing about large repositories, other
  languages, a busy daemon or other agents.

## Tests without a model

`go test ./bench/plugin-eval` runs in CI. It generates the plugin and checks
that every skill and tool a grader names exists there, that each case uses only
documented keys, that the fixture's callers are the hand-worked ones when
Gortex indexes it, and that each regex accepts a right answer and refuses wrong
ones. If you rename a skill or a tool, it fails until the grader follows.

It cannot tell whether a description still triggers its skill. Only a paid run
does.
