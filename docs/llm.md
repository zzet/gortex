# LLM features (optional)

Gortex can delegate code-intelligence work to an LLM. Two features, both **off by default** and gated on configuring a provider:

- **`ask` MCP tool** — a research agent that drives Gortex's own tools (search, callers, contracts, dependencies) to answer an open-ended question and returns a synthesized answer, instead of the calling agent issuing many tool calls itself. `chain: true` traces cross-system call chains.
- **`search_symbols` `assist` arg** — LLM-assisted ranking on `search_symbols`: `auto` (engage on natural-language queries only), `on`, `off`, `deep` (adds a body-grounded verification pass that reads candidate code + callers and honestly drops irrelevant matches).

## Providers

The backend is chosen by the `llm.provider` key. Every provider except `local` is pure Go — available in any build; only `local` needs a `-tags llama` build (it embeds llama.cpp). Any OpenAI-compatible endpoint can also be registered as a custom provider (see below).

| `llm.provider` | Backend | Needs |
|----------------|---------|-------|
| `local` | in-process llama.cpp | a `-tags llama` build + a `.gguf` model file |
| `anthropic` | Anthropic Messages API | `ANTHROPIC_API_KEY` |
| `openai` | OpenAI Chat Completions | `OPENAI_API_KEY` |
| `azure` | Azure OpenAI Service | `AZURE_OPENAI_ENDPOINT` (or `llm.azure.endpoint`) + `AZURE_OPENAI_API_KEY` + a deployment name |
| `ollama` | Ollama daemon | a running Ollama + a pulled model |
| `claudecli` | Claude Code CLI subprocess | the `claude` binary on `$PATH` (signed in once). **No API key — reuses your Claude Code subscription.** |
| `codex` | OpenAI Codex CLI subprocess | the `codex` binary on `$PATH` (signed in once). **No API key — reuses your Codex / ChatGPT sign-in.** |
| `copilot` | GitHub Copilot CLI subprocess | the `copilot` binary on `$PATH` (signed in via `gh`). **No API key.** |
| `cursor` | Cursor Agent CLI subprocess | the `cursor-agent` binary on `$PATH` (signed in once). **No API key.** |
| `opencode` | opencode CLI subprocess | the `opencode` binary on `$PATH` (signed in once). **No API key.** |
| `gemini` | Google Gemini `generateContent` REST | `GEMINI_API_KEY` |
| `bedrock` | AWS Bedrock Converse API (SigV4-signed, no AWS SDK) | `AWS_ACCESS_KEY_ID` + `AWS_SECRET_ACCESS_KEY` (+ optional `AWS_SESSION_TOKEN`) |
| `deepseek` | DeepSeek Chat Completions (OpenAI-compatible) | `DEEPSEEK_API_KEY` |
| `requesty` | Requesty gateway (OpenAI-compatible, one key for many vendors) — a [gateway preset](#gateway-presets) | `REQUESTY_API_KEY` |
| _`<custom>`_ | any OpenAI-compatible endpoint | registered with `gortex provider add` — see [Custom providers](#custom-providers) |

## Configuration

The `llm:` block goes in `~/.gortex/config.yaml`. A tracked repository's own `.gortex.yaml` is never read for `llm:`. A `.gortex.yaml` in the directory the daemon or `gortex mcp` starts in is ignored for `llm:` (and for `embedding.provider` / `api_url` / `api_model`) unless `GORTEX_ALLOW_LOCAL_PROVIDERS=1` is set in the daemon's environment, so a cloned repository cannot choose which program runs or where your prompts and keys go. When that variable is set, repo-local values win per field and the global file fills the rest.

> If you kept an `llm:` block in a repository's `.gortex.yaml`, move it to `~/.gortex/config.yaml`. Setting `GORTEX_ALLOW_LOCAL_PROVIDERS=1` in the daemon's environment only helps for a file in the daemon's working directory. The daemon logs a warning naming the settings it ignored.

Configure only the provider you use:

```yaml
# ~/.gortex/config.yaml
llm:
  provider: local            # local | anthropic | openai | azure | ollama | claudecli | codex | copilot | cursor | opencode | gemini | bedrock | deepseek | requesty | <custom>
  max_steps: 16              # agent tool-loop cap (provider-agnostic)

  local:                     # provider: local — requires a `-tags llama` build
    model: ~/models/qwen2.5-coder-7b-instruct-q4_k_m.gguf
    ctx: 4096                # context window in tokens
    gpu_layers: 999          # layers to offload to GPU (0 = CPU-only)
    template: chatml         # chatml | llama3

  anthropic:                 # provider: anthropic
    model: claude-sonnet-4-6  # or a tier sentinel: claude-haiku | claude-sonnet | claude-opus
    api_key_env: ANTHROPIC_API_KEY   # env var holding the key (this is the default)
    # base_url: https://api.anthropic.com
    # prompt_caching: true    # opt-in ephemeral caching of the system prompt + tool (off by default)
    # cache_ttl: 5m           # 5m (free refresh) | 1h (2x write cost)
    # thinking_mode: auto      # off | auto | manual | adaptive (freeform requests only)
    # thinking_budget_tokens: 8000   # manual-mode budget (min 1024)
    # effort: high            # output_config.effort: low|medium|high|max|xhigh (model-gated)

  openai:                    # provider: openai
    model: gpt-4o
    api_key_env: OPENAI_API_KEY
    # effort: high            # optional reasoning_effort (minimal|low|medium|high)

  azure:                     # provider: azure — Azure OpenAI Service
    deployment: my-gpt4o     # the Azure deployment name (selects the model)
    endpoint: https://my-resource.openai.azure.com   # or set AZURE_OPENAI_ENDPOINT
    api_version: "2024-10-21"
    api_key_env: AZURE_OPENAI_API_KEY

  ollama:                    # provider: ollama
    model: qwen2.5-coder:7b
    host: http://localhost:11434

  claudecli:                 # provider: claudecli — spawns the `claude` CLI per call
    # binary: claude          # binary name or absolute path (resolved via $PATH; default "claude")
    model: sonnet             # optional — forwarded as `--model`; empty = CLI default
    # args: ["--permission-mode", "plan"]   # extra args appended after our flags; a flag here overrides the matching headless default
    # timeout_seconds: 180    # cap per Complete call; 0 → 120s

  codex:                     # provider: codex — spawns the OpenAI `codex` CLI per call
    # binary: codex           # binary name or absolute path (resolved via $PATH; default "codex")
    model: gpt-5-codex        # optional — forwarded as `--model`; empty = CLI default
    # args: ["--sandbox", "workspace-write"]   # extra args inserted before the prompt
    # timeout_seconds: 180    # cap per Complete call; 0 → 180s

  copilot:                   # provider: copilot — spawns the GitHub `copilot` CLI per call
    model: claude-opus-4.1    # optional — forwarded as `--model`; empty = CLI default
    # timeout_seconds: 180

  cursor:                    # provider: cursor — spawns the `cursor-agent` CLI per call
    model: sonnet             # optional — forwarded as `--model`; empty = CLI default
    # timeout_seconds: 180

  opencode:                  # provider: opencode — spawns the `opencode` CLI per call
    model: anthropic/claude-sonnet-4-6   # opencode's provider/model form
    # timeout_seconds: 180

  gemini:                    # provider: gemini — Google Gemini generateContent REST
    model: gemini-3.8-flash  # default when omitted
    api_key_env: GEMINI_API_KEY
    # base_url: https://generativelanguage.googleapis.com

  bedrock:                   # provider: bedrock — AWS Bedrock Converse API (SigV4-signed)
    model_id: anthropic.claude-sonnet-4-20250514-v1:0
    region: us-east-1
    # access_key_env: AWS_ACCESS_KEY_ID
    # secret_key_env: AWS_SECRET_ACCESS_KEY
    # session_token_env: AWS_SESSION_TOKEN     # optional — for STS-issued creds
    # base_url: https://bedrock-runtime.us-east-1.amazonaws.com   # override for VPC endpoints

  deepseek:                  # provider: deepseek — OpenAI-compatible Chat Completions
    model: deepseek-chat
    api_key_env: DEEPSEEK_API_KEY
    # base_url: https://api.deepseek.com

  requesty:                  # provider: requesty, OpenAI-compatible gateway preset (https://docs.requesty.ai); every field optional, overrides the preset default
    model: openai/gpt-4o-mini   # vendor/model ids, e.g. anthropic/claude-sonnet-4-5, google/gemini-2.5-flash
    api_key_env: REQUESTY_API_KEY   # key from https://app.requesty.ai/api-keys
    # base_url: https://router.requesty.ai/v1   # EU: https://router.eu.requesty.ai/v1
    # effort: high            # optional reasoning_effort, forwarded to models that support it

  routing:                   # optional — model routing for the `ask` agent
    enabled: false           # off by default; every run uses the provider's model
    simple_model: claude-haiku-4-5    # low-complexity runs (empty = configured model)
    complex_model: claude-opus-4-7    # multi-hop / refactor-scale runs
```

Set `llm.gemini.model` to choose a model. `GORTEX_LLM_MODEL` overrides that
setting. Google's API routes the old `gemini-2.5-pro` endpoint to
`gemini-3.8-flash`. Gortex estimates for `gemini-3.8-flash` use the standard
input list rate of $1.50 per million tokens. Google lists an introductory
input rate of $0.75 per million through December 31, 2026.
[Google deprecations](https://aistudio.google.com/docs/deprecations#gemini-2.5-pro-models) ·
[Google pricing](https://aistudio.google.com/docs/whats-new-gemini-3.8#pricing)

**`claudecli` headless defaults.** A `claude -p` spawn otherwise loads the user's whole interactive configuration, none of which a one-shot completion wants. The provider therefore passes, by default:

| Flag | Why |
|---|---|
| `--settings '{"disableAllHooks":true}'` | The user's hooks run inside the spawn. A `SessionEnd` hook that fails in a headless context exits the CLI nonzero — and that failed the entire call. |
| `--tools ""` | Even under `--print` the CLI exposes `Bash` / `Read` / `Grep` / …, and a model that opens with a native tool call spends the single `--max-turns 1` turn on it: the run dies with `Reached max turns (1)`. `--allowed-tools` is **not** a substitute — it governs auto-approval, not availability, so the call is still attempted. |
| `--strict-mcp-config` | Skip the user's MCP servers: startup latency, plus more tools to be tempted by. |
| `--system-prompt` (instead of `--append-system-prompt`) | Appending leaves Claude Code's agentic persona, the discovered `CLAUDE.md` files and the injected environment block (“you are in `<cwd>`, which is not a git repository”) in force, and that context routinely beats the structured-output instruction — the reply comes back as a clarifying question instead of JSON. |

Every one of these is skipped when `llm.claudecli.args` already carries the same flag, so the config file is the final word: `args: ["--tools", "default"]` restores the built-in toolset, and a custom `--system-prompt` keeps gortex's schema instruction as an `--append-system-prompt` rider rather than dropping it.

**Local provider idle unload.** The in-process llama.cpp model is unloaded after sitting idle (freeing its memory), and reloaded lazily on the next call. Default idle TTL is 10 minutes; override with `GORTEX_LLM_IDLE_TTL` (a verbatim Go duration, e.g. `5m`); `0` / `off` / `none` disables idle unloading, keeping the model resident once loaded.

When `llm.routing.enabled` is true, each `ask` run is scored by graph-derived task complexity — chain-tracing mode, multi-hop keywords, and how broad a slice of the multi-repo graph is in scope — and dispatched to `simple_model` or `complex_model` *within the active provider* (a cheap single-hop lookup costs less; a cross-system trace gets the capable model). The chosen `model` and `complexity` ride on the `ask` response. An empty tier model falls back to the provider's configured model.

Env overrides: `GORTEX_LLM_PROVIDER`, `GORTEX_LLM_MODEL` (targets the active provider's model — for `azure` it sets the deployment; for a custom provider or gateway preset its `model`), `GORTEX_LLM_MAX_STEPS`, `GORTEX_LLM_{CLAUDECLI,CODEX,COPILOT,CURSOR,OPENCODE}_BINARY`, `GORTEX_LLM_BEDROCK_REGION`, `GORTEX_LLM_AZURE_{ENDPOINT,DEPLOYMENT,API_VERSION}`, `GORTEX_LLM_EFFORT` (a custom provider or preset sends it as `reasoning_effort`), `GORTEX_LLM_IDLE_TTL` (`local` provider only), and `GORTEX_LLM_ANTHROPIC_{PROMPT_CACHING,THINKING_MODE,HAIKU_MODEL,SONNET_MODEL,OPUS_MODEL}`. API keys are read from the env var named by `api_key_env` — never stored in the config file.

If the active provider can't be constructed (missing model or API key, `local` without a `-tags llama` build, `claudecli` / `codex` without the `claude` / `codex` binary on `$PATH`, `bedrock` without AWS credentials), the daemon logs a warning and the LLM features stay absent — the rest of Gortex is unaffected. If the `ask` tool isn't in `tools/list`, no provider is configured.

The `assist` prompts are tiered — terser for hosted frontier models, rule-heavy for small local ones. Built-in providers pick their tier automatically; a custom provider declares it with `prompt_profile` (default `small`, see below). `deep` mode in particular benefits from a 7B-class or hosted model; small local models are unreliable on its disambiguation cases.

## Custom providers

Any OpenAI-compatible Chat Completions endpoint — OpenRouter, Groq, Together, a self-hosted vLLM, an internal gateway — can be registered by name and then selected like a built-in:

```bash
gortex provider add groq \
  --base-url https://api.groq.com/openai/v1 \
  --model llama-3.3-70b-versatile \
  --api-key-env GROQ_API_KEY \
  --prompt-profile frontier \
  --price-input 0.59 --price-output 0.79
gortex provider list
gortex provider show groq
gortex provider remove groq
```

Then set `llm.provider: groq` (or `GORTEX_LLM_PROVIDER=groq`). Entries are stored in `providers.json` next to your config; a repo-local `.gortex/providers.json` is loaded only when `GORTEX_ALLOW_LOCAL_PROVIDERS=1` (so a cloned repo can't silently repoint your LLM calls). A custom provider may not shadow a built-in name; it may reuse a [gateway preset](#gateway-presets) name, and then replaces that preset. Per entry: `base_url` (http/https, including any version segment — gortex appends `/chat/completions`), `model`, optional `api_key_env` (omit for keyless local endpoints), `schema_mode` (`json_schema` (default) | `json_object` | `prompt` — use the looser modes for gateways without strict structured-output support), `prompt_profile`, `reasoning_effort`, extra headers, and informational USD pricing.

`prompt_profile` picks the `assist` prompt tier: `small` (the default — verbose, rule-heavy prompts written for small local models, the safe choice for a self-hosted 3B–8B model) or `frontier` (terse prompts for hosted frontier models, which lose quality when over-constrained). Set `--prompt-profile frontier` when the endpoint serves a frontier-class model, e.g. a gateway in front of Claude, GPT or Gemini. The same entries can live inline under `llm.custom.<name>` in config, with the same field names.

### Gateway presets

A gateway preset is a built-in, ready-made custom provider for a well-known OpenAI-compatible gateway: `llm.provider: <preset>` works with no `provider add` step, using the preset's base URL, default model, key env var, schema mode and prompt tier. `gortex provider list` shows the presets in their own section, and `gortex provider show <preset>` prints one.

| Preset | Base URL | Default model | Key | Prompt tier |
|--------|----------|---------------|-----|-------------|
| `aiapi-network` | `https://api.aiapi.network/v1` | `deepseek-v4.1-flash` | `AI_API_KEY` | `frontier` |
| `aigrow` | `https://aigrow.gg/v1` | `gpt-6.1-sol` | `AIGROW_API_KEY` | `frontier` |
| `airub` | `https://api.airub.ru/v1` | `gpt-5.4-mini` | `AIRUB_API_KEY` | `frontier` |
| `anubis-router` | `https://api.anubisrouter.com/v1` | `anthropic/claude-haiku-5.5` | `ANUBIS_ROUTER_API_KEY` | `frontier` |
| `api-route` | `https://global.api-route.com/v1` | `gpt-6.1-sol` | `API_ROUTE_API_KEY` | `frontier` |
| `atlara` | `https://api.atlara.ai/v1` | `deepseek/deepseek-v4-flash` | `ATLARA_API_KEY` | `frontier` |
| `atmorouter` | `https://atmorouter.dev/v1` | `ds/deepseek-flash` | `ATMOROUTER_API_KEY` | `frontier` |
| `brocoding` | `https://brocod.ing/v1` | `deepseek-v4.1` | `BROCODING_API_KEY` | `frontier` |
| `cheapaimodel` | `https://api.cheapaimodel.ai/v1` | `deepseek-v4-1-flash` | `CHEAPAIMODEL_API_KEY` | `frontier` |
| `cheaperinference` | `https://api.cheaperinference.com/v1` | `gpt-5.4-mini` | `CHEAPER_INFERENCE_API_KEY` | `frontier` |
| `cloudgpu` | `https://cloudgpu.app/v1` | `deepseek-v4.1-flash` | `CLOUDGPU_API_KEY` | `frontier` |
| `flatkey` | `https://router.flatkey.ai/v1` | `deepseek-v4-1-flash-1214` | `FLATKEY_API_KEY` | `frontier` |
| `fluence` | `https://api.fluence.cloud/v1` | `openai/gpt-4.1-mini` | `FLUENCE_API_KEY` | `frontier` |
| `haryai` | `https://api.haryai.com/v1` | `gpt-6-luna` | `HARYAI_API_KEY` | `frontier` |
| `hopscotch` | `https://api.hopscotchlabs.ai/v1` | `anthropic/claude-haiku-5-5` | `HOPSCOTCH_API_KEY` | `frontier` |
| `impact-relay` | `https://api.impact-relay.com/v1` | `deepseek-v4.1-flash-free` | `IMPACT_RELAY_API_KEY` | `frontier` |
| `infer` | `https://infer.flow7.org/v1` | `infer/gpt-6.1-terra:low-cost` | `INFER_API_KEY` | `frontier` |
| `kunavo` | `https://api.kunavo.com/v1` | `claude-haiku-4-5` | `KUNAVO_API_KEY` | `frontier` |
| `llm-buzz` | `https://api.llm.buzz/api/v1` | `openai/gpt-5.4-mini` | `LLM_BUZZ_API_KEY` | `frontier` |
| `llmtr` | `https://llmtr.com/v1` | `qwen/qwen3.8-flash` | `LLMTR_API_KEY` | `frontier` |
| `martllm` | `https://api.martllm.com/v1` | `deepseek/deepseek-v4-flash` | `MARTLLM_API_KEY` | `frontier` |
| `morse` | `https://inference.trymorse.ai/v1` | `deepseek-ai/deepseek-v4.1-flash-uncensored` | `MORSE_API_KEY` | `frontier` |
| `notholy` | `https://api.notholy.com/v1` | `notholy-vector-1214` | `NOTHOLY_API_KEY` | `frontier` |
| `opendesign-router` | `https://amr-link.open-design.ai/v1` | `deepseek-v4.1-flash` | `OPENDESIGN_ROUTER_API_KEY` | `frontier` |
| `opper` | `https://api.opper.ai/v3/compat` | `gpt-6.1-terra` | `OPPER_API_KEY` | `frontier` |
| `quicksilverpro` | `https://api.quicksilverpro.io/v1` | `deepseek-v4.1-flash-1214` | `QUICKSILVERPRO_API_KEY` | `frontier` |
| `requesty` | `https://router.requesty.ai/v1` (EU: `https://router.eu.requesty.ai/v1`) | `openai/gpt-4o-mini` | `REQUESTY_API_KEY` | `frontier` |
| `runcrate` | `https://api.runcrate.ai/v1` | `deepseek-ai/DeepSeek-V4.1-Flash` | `RUNCRATE_API_KEY` | `frontier` |
| `scrokroad` | `https://api.scrokroad.com/v1` | `deepseek-v4.1-flash-uncensored` | `SCROKROAD_API_KEY` | `frontier` |
| `standardcompute` | `https://api.stdcmpt.com/v1` (US: `https://us.stdcmpt.com/v1`) | `deepseek/deepseek-v4-flash` | `STANDARDCOMPUTE_API_KEY` | `frontier` |
| `teamorouter` | `https://api.teamorouter.com/v1` | `deepseek-v4-flash` | `TEAMOROUTER_API_KEY` | `frontier` |
| `voight` | `https://gateway.voight.xyz/v1` | `qwen/qwen3.8-27b` | `VOIGHT_API_KEY` | `frontier` |
| `worldrouter` | `https://inference-api.worldrouter.ai/v1` | `claude-sonnet-4-6:value-lite` | `WORLDROUTER_API_KEY` | `frontier` |
| `xindu` | `https://xindu.xyz/v1` | `gpt-6.1-sol` | `XINDU_API_KEY` | `frontier` |

For `opendesign-router`, get an API key from [OpenDesign Router](https://go.open-design.ai/?utm_source=affiliate&utm_medium=creator&utm_campaign=affiliate_evergreen&utm_content=aff_101&ref=30edc95c763d4ac292a57cca8fbe882d) *(partner referral link)* and export `OPENDESIGN_ROUTER_API_KEY`. Bare model IDs from `GET /v1/models` (such as `deepseek-v4.1-flash`, `claude-sonnet-5.5`, or `gemini-3.8-flash`) can be selected via `GORTEX_LLM_MODEL` or `gortex provider add opendesign-router --preset opendesign-router`.

For Xindu, use a [Chat Completions group](https://xindu.xyz/docs) and export
`XINDU_API_KEY`. The default is the example in the Chat documentation.
If the group uses another model, set `GORTEX_LLM_MODEL` to its exact ID
from the authenticated `GET /v1/models` list. Image-only keys cannot
serve these requests. The preset uses prompt-based JSON so it can work
without a common structured-output schema across group models.

The `kunavo` preset uses `schema_mode: prompt`. The tool-call response schema can leave the `args` object open, which [Claude structured outputs through Kunavo](https://kunavo.com/docs/chat#json-output) reject even with `strict: false`. Gortex puts the schema in the prompt and extracts JSON from the reply.

The `hopscotch` preset uses `schema_mode: prompt` for the same reason: with `json_schema`, its default `anthropic/claude-haiku-5-5` returned HTTP 400 on the tool-call schema (`additionalProperties` must be set to `false` on every object). The `anubis-router` preset has the same kind of default model, so it uses `prompt` too.

Hopscotch also serves embeddings through the same base URL and key. Pass `--embeddings-url https://api.hopscotchlabs.ai/v1 --embeddings-model cohere/embed-english-v3.0` (or set `embedding.provider: api` with that `api_url` and `api_model`) and put the Hopscotch key in `GORTEX_EMBEDDINGS_API_KEY`. Embedding model ids are the ones in `GET /v1/models` whose `uniblock.endpoint_families` includes `embeddings`.

The `aiapi-network`, `atmorouter`, `cheapaimodel`, `flatkey`, `haryai`, `impact-relay`, `notholy`, `quicksilverpro`, `scrokroad`, `teamorouter` and `voight` presets also send `reasoning_effort: none`: their default models reason by default, and the reasoning can use up the small output budget of the `assist` passes before any JSON is written. Kimi models accept `none` too. GLM models always reason: with `none` they returned HTTP 400 or an empty answer, and with the default effort they used up the 192-token expand budget, so they are not a good fit for `assist`.

For `quicksilverpro`, `reasoning_effort: none` was verified with the default model, `deepseek-v4.1-flash-1214`. Other models may need a different setting: `glm-5.4` and `gpt-6.2-sol`, for example, reject `none` with HTTP 400 and accept `low`. When you change `GORTEX_LLM_MODEL`, set `GORTEX_LLM_EFFORT` to a value that model supports.

When `llm.provider` names `X`, gortex resolves it in this order: a true built-in provider `X` → your custom provider `X` (global `providers.json`, the opt-in repo-local one, or inline `llm.custom.X`) → the preset `X`. Your own entry always wins over a same-named preset, as a whole — no preset field leaks into it. `GORTEX_LLM_MODEL` / `GORTEX_LLM_EFFORT` apply on top of whichever entry is resolved.

To customise a preset, copy it into your own entry and override fields:

```bash
gortex provider add requesty-eu --preset requesty \
  --base-url https://router.eu.requesty.ai/v1 \
  --model anthropic/claude-sonnet-4-5
```

The legacy `llm.requesty:` block (from when `requesty` was a built-in provider) is still honoured: its `model`, `api_key_env`, `base_url` (with or without the `/v1` segment) and `effort` override the preset defaults, so existing configs need no change.

### Adding a provider

- A new **wire protocol or auth scheme** (a non-OpenAI request format, SigV4, a deployment-in-path URL, a CLI subprocess) is a built-in provider: a package under `internal/llm/provider/`.
- A new **OpenAI-compatible gateway** (`/chat/completions` with a Bearer key) is not: users can register it today with `gortex provider add <name> --base-url … --model … --api-key-env … --prompt-profile frontier`, and a widely used one can ship as a one-entry addition to the preset table in `internal/llm/presets.go`.
