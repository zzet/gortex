// Package llm — OpenAI-compatible gateway presets.
//
// A gateway that speaks the OpenAI Chat Completions wire format with a
// Bearer key needs no code of its own: it is a CustomProvider with known
// defaults. Presets are those defaults, shipped in the binary, so
// `llm.provider: <preset>` works without a `gortex provider add` step.
//
// The rule for new providers: a new wire protocol or auth scheme is a
// built-in provider package; a new OpenAI-compatible gateway is one
// entry in gatewayPresets.
package llm

import (
	"maps"
	"sort"
	"strings"
)

// gatewayPresets maps a preset name to its CustomProvider defaults.
// Preset names are deliberately not reserved: a user custom provider of
// the same name (providers.json or inline `llm.custom`) always wins.
var gatewayPresets = map[string]CustomProvider{
	// AI API (https://docs.aiapi.network) serves models from several labs
	// over the OpenAI Chat Completions API; model ids are bare (list: GET
	// /v1/models, needs the key). The default model reasons by default, which
	// can spend the whole 192-token expand budget before any JSON; "none"
	// turns that off.
	"aiapi-network": {
		BaseURL:         "https://api.aiapi.network/v1",
		Model:           "deepseek-v4.1-flash",
		APIKeyEnv:       "AI_API_KEY",
		SchemaMode:      "json_schema",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// AIGROW (https://aigrow.gg/ai-api/guide) serves Claude, GPT, Gemini,
	// Grok, Qwen and Kimi models over the OpenAI Chat Completions API with
	// bare model ids (list with prices: GET /v1/models, no key needed). The
	// default model reasons; on the expand pass "low" kept it to 62-76
	// reasoning tokens, so the JSON fits in the 192-token budget.
	"aigrow": {
		BaseURL:         "https://aigrow.gg/v1",
		Model:           "gpt-6.1-sol",
		APIKeyEnv:       "AIGROW_API_KEY",
		SchemaMode:      "json_schema",
		PromptProfile:   "frontier",
		ReasoningEffort: "low",
	},
	// airub (https://airub.ru/docs) is an OpenAI-compatible API for GPT,
	// Claude, Gemini, Grok and other models; model ids are bare (list:
	// GET /v1/models, needs the key).
	"airub": {
		BaseURL:       "https://api.airub.ru/v1",
		Model:         "gpt-5.4-mini",
		APIKeyEnv:     "AIRUB_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// Anubis Router (https://anubisrouter.com/docs) is an OpenAI-compatible
	// gateway for Claude, GPT, Gemini, DeepSeek and other models, including
	// uncensored open-weight ones; model ids carry a vendor prefix (list:
	// GET /v1/models, needs the key). Prompt mode keeps open tool arguments
	// out of Claude's response schema.
	"anubis-router": {
		BaseURL:       "https://api.anubisrouter.com/v1",
		Model:         "anthropic/claude-haiku-5.5",
		APIKeyEnv:     "ANUBIS_ROUTER_API_KEY",
		SchemaMode:    "prompt",
		PromptProfile: "frontier",
	},
	// API Route (https://www.api-route.com/docs/overview) uses the
	// OpenAI Chat Completions API with bare model ids.
	"api-route": {
		BaseURL:       "https://global.api-route.com/v1",
		Model:         "gpt-6.1-sol",
		APIKeyEnv:     "API_ROUTE_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// Atlara (https://cloud.atlara.ai/docs) is a local-first,
	// OpenAI-compatible API; most model ids are bare, a few carry a
	// vendor prefix (list: GET /v1/models, needs the key). The default
	// model answers the expand pass with JSON without a reasoning setting.
	"atlara": {
		BaseURL:       "https://api.atlara.ai/v1",
		Model:         "deepseek/deepseek-v4-flash",
		APIKeyEnv:     "ATLARA_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// AtmoRouter (https://atmorouter.dev/docs) is a third-party, prepaid,
	// pay-as-you-go OpenAI-compatible gateway. Model ids have a family prefix
	// (e.g. ds/). GET /v1/models is public. Inference requires the key.
	// "none" leaves more of the 192-token expand budget for JSON.
	"atmorouter": {
		BaseURL:         "https://atmorouter.dev/v1",
		Model:           "ds/deepseek-flash",
		APIKeyEnv:       "ATMOROUTER_API_KEY",
		SchemaMode:      "json_schema",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// Brocoding (https://brocod.ing/models) is a pay-as-you-go gateway for
	// Claude, GPT, Gemini, DeepSeek, GLM, Kimi and other models over the
	// OpenAI Chat Completions API; model ids are bare (list: GET /v1/models,
	// needs the key). The default model answers the expand pass with JSON
	// without a reasoning setting.
	"brocoding": {
		BaseURL:       "https://brocod.ing/v1",
		Model:         "deepseek-v4.1",
		APIKeyEnv:     "BROCODING_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// cheapaimodel (https://cheapaimodel.ai/docs) serves DeepSeek, GLM,
	// Kimi and Grok models over the OpenAI Chat Completions API; model ids
	// are bare (list: https://cheapaimodel.ai/models). The default model
	// reasons by default, which can spend the whole 192-token expand
	// budget before any JSON; "none" turns that off.
	"cheapaimodel": {
		BaseURL:         "https://api.cheapaimodel.ai/v1",
		Model:           "deepseek-v4-1-flash",
		APIKeyEnv:       "CHEAPAIMODEL_API_KEY",
		SchemaMode:      "json_schema",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// Cheaper Inference (https://cheaperinference.com/docs) is an
	// OpenAI-compatible gateway; model ids are bare (no vendor prefix).
	"cheaperinference": {
		BaseURL:       "https://api.cheaperinference.com/v1",
		Model:         "gpt-5.4-mini",
		APIKeyEnv:     "CHEAPER_INFERENCE_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// CloudGPU (https://cloudgpu.app/api/docs) serves DeepSeek, Kimi,
	// GLM and other models over the OpenAI Chat Completions API; model
	// ids are bare (list: GET /v1/models).
	"cloudgpu": {
		BaseURL:       "https://cloudgpu.app/v1",
		Model:         "deepseek-v4.1-flash",
		APIKeyEnv:     "CLOUDGPU_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// Flatkey (https://docs.flatkey.ai/api-reference/overview) serves
	// DeepSeek, GLM, Qwen, Kimi and Gemini models over the OpenAI Chat
	// Completions API; model ids are bare (list: GET /v1/models, needs the
	// key). The default model reasons by default, which can spend the whole
	// 192-token expand budget before any JSON; "none" turns that off.
	"flatkey": {
		BaseURL:         "https://router.flatkey.ai/v1",
		Model:           "deepseek-v4-1-flash-1214",
		APIKeyEnv:       "FLATKEY_API_KEY",
		SchemaMode:      "json_schema",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// Fluence Inference (https://inference.fluence.cloud) is an
	// OpenAI-compatible API; model ids are "vendor/model" (list: GET
	// /v1/models, no key needed). The default model does not reason, so the
	// 192-token expand budget goes to the JSON.
	"fluence": {
		BaseURL:       "https://api.fluence.cloud/v1",
		Model:         "openai/gpt-4.1-mini",
		APIKeyEnv:     "FLUENCE_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// HaryAI (https://haryai.com/en/docs/api) is a third-party
	// OpenAI-compatible gateway; model ids are bare (list: GET /v1/models,
	// needs the key). The default model reasons by default, which can spend
	// the whole 192-token expand budget before any JSON; "none" turns that off.
	"haryai": {
		BaseURL:         "https://api.haryai.com/v1",
		Model:           "gpt-6-luna",
		APIKeyEnv:       "HARYAI_API_KEY",
		SchemaMode:      "json_schema",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// Hopscotch (https://docs.hopscotchlabs.ai/integrations/overview) is an
	// OpenAI-compatible LLM router; model ids are pinned "provider/model"
	// (a bare id is rejected; list: GET /v1/models, needs the key).
	// Prompt mode keeps open tool arguments out of Claude's response schema.
	"hopscotch": {
		BaseURL:       "https://api.hopscotchlabs.ai/v1",
		Model:         "anthropic/claude-haiku-5-5",
		APIKeyEnv:     "HOPSCOTCH_API_KEY",
		SchemaMode:    "prompt",
		PromptProfile: "frontier",
	},
	// Impact Relay (https://impact-relay.com/docs) is an OpenAI-compatible
	// gateway; model ids are bare (list: GET /v1/models). The default
	// model is zero-priced and reasons by default, which can spend the
	// whole 192-token expand budget before any JSON; "none" turns that off.
	"impact-relay": {
		BaseURL:         "https://api.impact-relay.com/v1",
		Model:           "deepseek-v4.1-flash-free",
		APIKeyEnv:       "IMPACT_RELAY_API_KEY",
		SchemaMode:      "json_schema",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// Infer (https://infer.flow7.org/docs) is an OpenAI-compatible API;
	// model ids are "infer/<model>:<route>", where the route (low-cost,
	// balanced, stable, official) picks the price tier (list: the public
	// catalog at https://infer.flow7.org/api/public/catalog).
	"infer": {
		BaseURL:       "https://infer.flow7.org/v1",
		Model:         "infer/gpt-6.1-terra:low-cost",
		APIKeyEnv:     "INFER_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// Kunavo (https://kunavo.com/docs/quickstart) uses bare model IDs.
	// Prompt mode keeps open tool arguments out of Claude's response schema.
	"kunavo": {
		BaseURL:       "https://api.kunavo.com/v1",
		Model:         "claude-haiku-4-5",
		APIKeyEnv:     "KUNAVO_API_KEY",
		SchemaMode:    "prompt",
		PromptProfile: "frontier",
	},
	// llm.buzz (https://llm.buzz) is an OpenAI-compatible gateway; model
	// ids carry a vendor prefix (list: GET /api/v1/models).
	"llm-buzz": {
		BaseURL:       "https://api.llm.buzz/api/v1",
		Model:         "openai/gpt-5.4-mini",
		APIKeyEnv:     "LLM_BUZZ_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// LLMTR (https://llmtr.com) is an OpenAI-compatible gateway; model
	// ids carry a vendor prefix (list: GET /v1/models).
	"llmtr": {
		BaseURL:       "https://llmtr.com/v1",
		Model:         "qwen/qwen3.8-flash",
		APIKeyEnv:     "LLMTR_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// MartLLM (https://martllm.com/docs/quickstart) is an OpenAI-compatible
	// gateway; model ids carry a vendor prefix (list: GET /v1/models, no key
	// needed). Existing UberLLM accounts and keys keep working.
	"martllm": {
		BaseURL:       "https://api.martllm.com/v1",
		Model:         "deepseek/deepseek-v4-flash",
		APIKeyEnv:     "MARTLLM_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// Morse (https://trymorse.ai/inference/docs) is a private
	// OpenAI-compatible API whose catalog includes uncensored open-weight
	// models; model ids carry a vendor prefix (list: GET /v1/models).
	"morse": {
		BaseURL:       "https://inference.trymorse.ai/v1",
		Model:         "deepseek-ai/deepseek-v4.1-flash-uncensored",
		APIKeyEnv:     "MORSE_API_KEY",
		SchemaMode:    "prompt", // this model doesn't list response_format or structured_outputs in GET /v1/models
		PromptProfile: "frontier",
	},
	// NotHoly (https://docs.notholy.com) serves abliterated open-weight
	// models over the OpenAI Chat Completions API; model ids are bare (list:
	// GET /v1/models, no key needed). The default model reasons at "low"
	// unless told otherwise, and it lists "off", so "none" turns reasoning off
	// and leaves the 192-token expand budget for the JSON. response_format is
	// passed to the model as is, so the schema goes in the prompt.
	"notholy": {
		BaseURL:         "https://api.notholy.com/v1",
		Model:           "notholy-vector-1214",
		APIKeyEnv:       "NOTHOLY_API_KEY",
		SchemaMode:      "prompt",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// OpenDesign Router (https://router.open-design.ai) is an OpenAI-compatible
	// multi-model gateway serving Claude, GPT, Gemini, DeepSeek and other models
	// with bare model ids (list: GET /v1/models, needs the key).
	"opendesign-router": {
		BaseURL:       "https://amr-link.open-design.ai/v1",
		Model:         "deepseek-v4.1-flash",
		APIKeyEnv:     "OPENDESIGN_ROUTER_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// Opper (https://docs.opper.ai) is an EU-hosted OpenAI-compatible
	// gateway at /v3/compat (no /v1); model ids are bare pool names, and a
	// "provider/model" id such as "azure/gpt-5.5" pins one route.
	"opper": {
		BaseURL:       "https://api.opper.ai/v3/compat",
		Model:         "gpt-6.1-terra",
		APIKeyEnv:     "OPPER_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// QuickSilver Pro (https://quicksilverpro.io/docs) serves DeepSeek, Qwen,
	// GLM, Kimi, GPT, Gemini and other models over the OpenAI Chat
	// Completions API; model ids are bare (list: GET /v1/models, needs the
	// key). The default model reasons by default, which can spend the whole
	// 192-token expand budget before any JSON; "none" turns that off.
	"quicksilverpro": {
		BaseURL:         "https://api.quicksilverpro.io/v1",
		Model:           "deepseek-v4.1-flash-1214",
		APIKeyEnv:       "QUICKSILVERPRO_API_KEY",
		SchemaMode:      "json_schema",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// Requesty (https://docs.requesty.ai) fronts many vendors behind one
	// key; model ids carry a vendor prefix. Regional routers:
	// https://router.eu.requesty.ai/v1 (and .us / .ap).
	"requesty": {
		BaseURL:       "https://router.requesty.ai/v1",
		Model:         "openai/gpt-4o-mini",
		APIKeyEnv:     "REQUESTY_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// Runcrate (https://www.runcrate.ai/inference/pricing) serves open
	// models over the OpenAI Chat Completions API; model ids carry a
	// vendor prefix.
	"runcrate": {
		BaseURL:       "https://api.runcrate.ai/v1",
		Model:         "deepseek-ai/DeepSeek-V4.1-Flash",
		APIKeyEnv:     "RUNCRATE_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// Scrokroad (https://scrokroad.com/docs/quickstart) serves open-weight
	// models, including uncensored variants, over the OpenAI Chat
	// Completions API; model ids are bare (list: GET /v1/models, needs a key).
	// The default model reasons unless told otherwise and accepts "none",
	// which leaves the 192-token expand budget for the JSON.
	"scrokroad": {
		BaseURL:         "https://api.scrokroad.com/v1",
		Model:           "deepseek-v4.1-flash-uncensored",
		APIKeyEnv:       "SCROKROAD_API_KEY",
		SchemaMode:      "prompt",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// Standard Compute (https://docs.standardcompute.com) is an
	// OpenAI-compatible gateway; model ids carry a vendor prefix (list:
	// GET /v1/models). US endpoint: https://us.stdcmpt.com/v1.
	"standardcompute": {
		BaseURL:       "https://api.stdcmpt.com/v1",
		Model:         "deepseek/deepseek-v4-flash",
		APIKeyEnv:     "STANDARDCOMPUTE_API_KEY",
		SchemaMode:    "json_schema",
		PromptProfile: "frontier",
	},
	// TeamoRouter (https://teamorouter.com) is an OpenAI-compatible gateway;
	// model ids are bare slugs (list: GET /v1/models with the key). Its default
	// model reasons by default (127-226 reasoning tokens on a 192-token expand
	// request); "none" turns that off and the JSON still comes back.
	"teamorouter": {
		BaseURL:         "https://api.teamorouter.com/v1",
		Model:           "deepseek-v4-flash",
		APIKeyEnv:       "TEAMOROUTER_API_KEY",
		SchemaMode:      "json_schema",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// Voight (https://docs.voight.xyz/gateway/quickstart) is an
	// OpenAI-compatible API for Qwen, GLM, Gemini and gpt-oss models; model
	// ids carry a vendor prefix (list with prices: GET /v1/models, no key
	// needed). The default model reasons unless effort is "none".
	"voight": {
		BaseURL:         "https://gateway.voight.xyz/v1",
		Model:           "qwen/qwen3.8-27b",
		APIKeyEnv:       "VOIGHT_API_KEY",
		SchemaMode:      "json_schema",
		PromptProfile:   "frontier",
		ReasoningEffort: "none",
	},
	// WorldRouter (https://router.worldclaw.ai) is an OpenAI-compatible
	// multi-model gateway; model ids are bare (list: GET /v1/models). The
	// ":value-lite" suffix picks one of its pricing routes for the same model.
	// Claude models there ignore a strict json_schema response_format (the
	// reply came back as Markdown) but honour json_object, and do not reason
	// unless asked, so the 192-token expand budget goes to the JSON.
	"worldrouter": {
		BaseURL:       "https://inference-api.worldrouter.ai/v1",
		Model:         "claude-sonnet-4-6:value-lite",
		APIKeyEnv:     "WORLDROUTER_API_KEY",
		SchemaMode:    "json_object",
		PromptProfile: "frontier",
	},
	// Xindu exposes a different model set for each key group. Use the
	// documented Chat example and prompt-based JSON so changing groups
	// does not assume support for a particular response_format.
	"xindu": {
		BaseURL:       "https://xindu.xyz/v1",
		Model:         "gpt-6.1-sol",
		APIKeyEnv:     "XINDU_API_KEY",
		SchemaMode:    "prompt",
		PromptProfile: "frontier",
	},
}

// Preset returns the named gateway preset (matched case-insensitively
// after trimming). The returned value is a copy the caller may modify.
func Preset(name string) (CustomProvider, bool) {
	cp, ok := gatewayPresets[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return CustomProvider{}, false
	}
	cp.Headers = maps.Clone(cp.Headers)
	return cp, true
}

// withLegacyPresetBlock overlays a preset's pre-preset config block —
// `llm.requesty:` from when requesty was a built-in — on the preset
// defaults, so existing configs resolve to exactly the endpoint, model,
// key and effort they did before. Set fields win over the preset.
func (c Config) withLegacyPresetBlock(name string, cp CustomProvider) CustomProvider {
	if name != "requesty" {
		return cp
	}
	r := c.Requesty
	if v := strings.TrimSpace(r.Model); v != "" {
		cp.Model = v
	}
	if v := strings.TrimSpace(r.APIKeyEnv); v != "" {
		cp.APIKeyEnv = v
	}
	if v := strings.TrimSpace(r.BaseURL); v != "" {
		// The built-in accepted the router URL with or without its "/v1"
		// segment and always called "<host>/v1/chat/completions".
		cp.BaseURL = strings.TrimSuffix(strings.TrimRight(v, "/"), "/v1") + "/v1"
	}
	if v := strings.TrimSpace(r.Effort); v != "" {
		cp.ReasoningEffort = v
	}
	return cp
}

// RetiredPresetHint returns the upgrade hint for a gateway preset that was
// removed, or "" for any other name, so a config that still selects it
// is told what to use instead of only "unknown provider".
func RetiredPresetHint(name string) string {
	if strings.EqualFold(strings.TrimSpace(name), "uberllm") {
		return `the "uberllm" preset was removed: UberLLM is now MartLLM, set llm.provider: martllm and MARTLLM_API_KEY (same key), see docs/upgrade-v0.64.15.md`
	}
	return ""
}

// PresetNames returns the gateway preset names, sorted.
func PresetNames() []string {
	names := make([]string, 0, len(gatewayPresets))
	for name := range gatewayPresets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
