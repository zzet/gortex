package llm

import "testing"

// withPreset installs a gateway preset for the duration of a test.
func withPreset(t *testing.T, name string, cp CustomProvider) {
	t.Helper()
	gatewayPresets[name] = cp
	t.Cleanup(func() { delete(gatewayPresets, name) })
}

func TestPreset_ReturnsCopy(t *testing.T) {
	withPreset(t, "testgw", CustomProvider{BaseURL: "https://preset/v1", Model: "m", Headers: map[string]string{"x": "1"}})
	cp, ok := Preset(" TestGW ")
	if !ok {
		t.Fatal("preset lookup should be case-insensitive")
	}
	cp.Headers["x"] = "mutated"
	if again, _ := Preset("testgw"); again.Headers["x"] != "1" {
		t.Error("Preset must hand out a copy of the headers map")
	}
	if _, ok := Preset("nope"); ok {
		t.Error("unknown preset must not resolve")
	}
}

func TestPresetNames_SortedAndNotReserved(t *testing.T) {
	names := PresetNames()
	for i := 1; i < len(names); i++ {
		if names[i-1] > names[i] {
			t.Errorf("PresetNames not sorted: %v", names)
		}
	}
	for _, name := range names {
		if _, ok := Preset(name); !ok {
			t.Errorf("listed preset %q does not resolve", name)
		}
	}
}

// TestConfig_ActiveCustom_PresetResolution pins the resolution order for
// llm.provider: a true built-in, then the user's custom provider, then
// a gateway preset.
func TestConfig_ActiveCustom_PresetResolution(t *testing.T) {
	preset := CustomProvider{BaseURL: "https://preset/v1", Model: "preset-model", APIKeyEnv: "PRESET_KEY", PromptProfile: "frontier"}
	withPreset(t, "testgw", preset)
	withPreset(t, "openai", preset) // a built-in name must never resolve to a preset

	// Preset only.
	c := Config{Provider: "testgw"}
	cp, ok := c.ActiveCustom()
	if !ok || cp.BaseURL != "https://preset/v1" || cp.Model != "preset-model" {
		t.Fatalf("preset not resolved: %+v ok=%v", cp, ok)
	}
	if !c.IsEnabled() || c.ActiveModel() != "preset-model" || ProfileFor(c) != ProfileFrontier {
		t.Errorf("preset config: enabled=%v model=%q profile=%v", c.IsEnabled(), c.ActiveModel(), ProfileFor(c))
	}

	// A shipped preset resolves with no setup.
	ci := Config{Provider: "cheaperinference"}
	cp, ok = ci.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.cheaperinference.com/v1" || cp.Model != "gpt-5.4-mini" || cp.APIKeyEnv != "CHEAPER_INFERENCE_API_KEY" || ProfileFor(ci) != ProfileFrontier {
		t.Errorf("cheaperinference preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(ci))
	}

	aan := Config{Provider: "aiapi-network"}
	cp, ok = aan.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.aiapi.network/v1" || cp.Model != "deepseek-v4.1-flash" || cp.APIKeyEnv != "AI_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "none" || ProfileFor(aan) != ProfileFrontier {
		t.Errorf("aiapi-network preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(aan))
	}

	ag := Config{Provider: "aigrow"}
	cp, ok = ag.ActiveCustom()
	if !ok || cp.BaseURL != "https://aigrow.gg/v1" || cp.Model != "gpt-6.1-sol" || cp.APIKeyEnv != "AIGROW_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "low" || ProfileFor(ag) != ProfileFrontier {
		t.Errorf("aigrow preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(ag))
	}

	arb := Config{Provider: "airub"}
	cp, ok = arb.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.airub.ru/v1" || cp.Model != "gpt-5.4-mini" || cp.APIKeyEnv != "AIRUB_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "" || ProfileFor(arb) != ProfileFrontier {
		t.Errorf("airub preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(arb))
	}

	anu := Config{Provider: "anubis-router"}
	cp, ok = anu.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.anubisrouter.com/v1" || cp.Model != "anthropic/claude-haiku-5.5" || cp.APIKeyEnv != "ANUBIS_ROUTER_API_KEY" || cp.SchemaMode != "prompt" || cp.ReasoningEffort != "" || ProfileFor(anu) != ProfileFrontier {
		t.Errorf("anubis-router preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(anu))
	}

	route := Config{Provider: "api-route"}
	cp, ok = route.ActiveCustom()
	if !ok || cp.BaseURL != "https://global.api-route.com/v1" || cp.Model != "gpt-6.1-sol" || cp.APIKeyEnv != "API_ROUTE_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(route) != ProfileFrontier {
		t.Errorf("api-route preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(route))
	}

	atl := Config{Provider: "atlara"}
	cp, ok = atl.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.atlara.ai/v1" || cp.Model != "deepseek/deepseek-v4-flash" || cp.APIKeyEnv != "ATLARA_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "" || ProfileFor(atl) != ProfileFrontier {
		t.Errorf("atlara preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(atl))
	}

	atmo := Config{Provider: "atmorouter"}
	cp, ok = atmo.ActiveCustom()
	if !ok || cp.BaseURL != "https://atmorouter.dev/v1" || cp.Model != "ds/deepseek-flash" || cp.APIKeyEnv != "ATMOROUTER_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "none" || ProfileFor(atmo) != ProfileFrontier {
		t.Errorf("atmorouter preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(atmo))
	}

	fk := Config{Provider: "flatkey"}
	cp, ok = fk.ActiveCustom()
	if !ok || cp.BaseURL != "https://router.flatkey.ai/v1" || cp.Model != "deepseek-v4-1-flash-1214" || cp.APIKeyEnv != "FLATKEY_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "none" || ProfileFor(fk) != ProfileFrontier {
		t.Errorf("flatkey preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(fk))
	}

	flu := Config{Provider: "fluence"}
	cp, ok = flu.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.fluence.cloud/v1" || cp.Model != "openai/gpt-4.1-mini" || cp.APIKeyEnv != "FLUENCE_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "" || ProfileFor(flu) != ProfileFrontier {
		t.Errorf("fluence preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(flu))
	}

	ha := Config{Provider: "haryai"}
	cp, ok = ha.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.haryai.com/v1" || cp.Model != "gpt-6-luna" || cp.APIKeyEnv != "HARYAI_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "none" || ProfileFor(ha) != ProfileFrontier {
		t.Errorf("haryai preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(ha))
	}

	hop := Config{Provider: "hopscotch"}
	cp, ok = hop.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.hopscotchlabs.ai/v1" || cp.Model != "anthropic/claude-haiku-5-5" || cp.APIKeyEnv != "HOPSCOTCH_API_KEY" || cp.SchemaMode != "prompt" || ProfileFor(hop) != ProfileFrontier {
		t.Errorf("hopscotch preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(hop))
	}

	inf := Config{Provider: "infer"}
	cp, ok = inf.ActiveCustom()
	if !ok || cp.BaseURL != "https://infer.flow7.org/v1" || cp.Model != "infer/gpt-6.1-terra:low-cost" || cp.APIKeyEnv != "INFER_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(inf) != ProfileFrontier {
		t.Errorf("infer preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(inf))
	}

	kunavo := Config{Provider: "kunavo"}
	cp, ok = kunavo.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.kunavo.com/v1" || cp.Model != "claude-haiku-4-5" || cp.APIKeyEnv != "KUNAVO_API_KEY" || cp.SchemaMode != "prompt" || cp.ReasoningEffort != "" || ProfileFor(kunavo) != ProfileFrontier {
		t.Errorf("kunavo preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(kunavo))
	}

	buzz := Config{Provider: "llm-buzz"}
	cp, ok = buzz.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.llm.buzz/api/v1" || cp.Model != "openai/gpt-5.4-mini" || cp.APIKeyEnv != "LLM_BUZZ_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(buzz) != ProfileFrontier {
		t.Errorf("llm-buzz preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(buzz))
	}

	ir := Config{Provider: "impact-relay"}
	cp, ok = ir.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.impact-relay.com/v1" || cp.Model != "deepseek-v4.1-flash-free" || cp.APIKeyEnv != "IMPACT_RELAY_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "none" || ProfileFor(ir) != ProfileFrontier {
		t.Errorf("impact-relay preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(ir))
	}

	lt := Config{Provider: "llmtr"}
	cp, ok = lt.ActiveCustom()
	if !ok || cp.BaseURL != "https://llmtr.com/v1" || cp.Model != "qwen/qwen3.8-flash" || cp.APIKeyEnv != "LLMTR_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(lt) != ProfileFrontier {
		t.Errorf("llmtr preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(lt))
	}

	morse := Config{Provider: "morse"}
	cp, ok = morse.ActiveCustom()
	if !ok || cp.BaseURL != "https://inference.trymorse.ai/v1" || cp.Model != "deepseek-ai/deepseek-v4.1-flash-uncensored" || cp.APIKeyEnv != "MORSE_API_KEY" || cp.SchemaMode != "prompt" || ProfileFor(morse) != ProfileFrontier {
		t.Errorf("morse preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(morse))
	}

	nh := Config{Provider: "notholy"}
	cp, ok = nh.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.notholy.com/v1" || cp.Model != "notholy-vector-1214" || cp.APIKeyEnv != "NOTHOLY_API_KEY" || cp.SchemaMode != "prompt" || cp.ReasoningEffort != "none" || ProfileFor(nh) != ProfileFrontier {
		t.Errorf("notholy preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(nh))
	}

	odr := Config{Provider: "opendesign-router"}
	cp, ok = odr.ActiveCustom()
	if !ok || cp.BaseURL != "https://amr-link.open-design.ai/v1" || cp.Model != "deepseek-v4.1-flash" || cp.APIKeyEnv != "OPENDESIGN_ROUTER_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(odr) != ProfileFrontier {
		t.Errorf("opendesign-router preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(odr))
	}

	sr := Config{Provider: "scrokroad"}
	cp, ok = sr.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.scrokroad.com/v1" || cp.Model != "deepseek-v4.1-flash-uncensored" || cp.APIKeyEnv != "SCROKROAD_API_KEY" || cp.SchemaMode != "prompt" || cp.ReasoningEffort != "none" || ProfileFor(sr) != ProfileFrontier {
		t.Errorf("scrokroad preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(sr))
	}

	opper := Config{Provider: "opper"}
	cp, ok = opper.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.opper.ai/v3/compat" || cp.Model != "gpt-6.1-terra" || cp.APIKeyEnv != "OPPER_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(opper) != ProfileFrontier {
		t.Errorf("opper preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(opper))
	}

	qsp := Config{Provider: "quicksilverpro"}
	cp, ok = qsp.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.quicksilverpro.io/v1" || cp.Model != "deepseek-v4.1-flash-1214" || cp.APIKeyEnv != "QUICKSILVERPRO_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "none" || ProfileFor(qsp) != ProfileFrontier {
		t.Errorf("quicksilverpro preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(qsp))
	}

	cg := Config{Provider: "cloudgpu"}
	cp, ok = cg.ActiveCustom()
	if !ok || cp.BaseURL != "https://cloudgpu.app/v1" || cp.Model != "deepseek-v4.1-flash" || cp.APIKeyEnv != "CLOUDGPU_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(cg) != ProfileFrontier {
		t.Errorf("cloudgpu preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(cg))
	}

	rc := Config{Provider: "runcrate"}
	cp, ok = rc.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.runcrate.ai/v1" || cp.Model != "deepseek-ai/DeepSeek-V4.1-Flash" || cp.APIKeyEnv != "RUNCRATE_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(rc) != ProfileFrontier {
		t.Errorf("runcrate preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(rc))
	}

	bro := Config{Provider: "brocoding"}
	cp, ok = bro.ActiveCustom()
	if !ok || cp.BaseURL != "https://brocod.ing/v1" || cp.Model != "deepseek-v4.1" || cp.APIKeyEnv != "BROCODING_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(bro) != ProfileFrontier {
		t.Errorf("brocoding preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(bro))
	}

	cam := Config{Provider: "cheapaimodel"}
	cp, ok = cam.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.cheapaimodel.ai/v1" || cp.Model != "deepseek-v4-1-flash" || cp.APIKeyEnv != "CHEAPAIMODEL_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "none" || ProfileFor(cam) != ProfileFrontier {
		t.Errorf("cheapaimodel preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(cam))
	}

	sc := Config{Provider: "standardcompute"}
	cp, ok = sc.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.stdcmpt.com/v1" || cp.Model != "deepseek/deepseek-v4-flash" || cp.APIKeyEnv != "STANDARDCOMPUTE_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(sc) != ProfileFrontier {
		t.Errorf("standardcompute preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(sc))
	}

	tr := Config{Provider: "teamorouter"}
	cp, ok = tr.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.teamorouter.com/v1" || cp.Model != "deepseek-v4-flash" || cp.APIKeyEnv != "TEAMOROUTER_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "none" || ProfileFor(tr) != ProfileFrontier {
		t.Errorf("teamorouter preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(tr))
	}

	ml := Config{Provider: "martllm"}
	cp, ok = ml.ActiveCustom()
	if !ok || cp.BaseURL != "https://api.martllm.com/v1" || cp.Model != "deepseek/deepseek-v4-flash" || cp.APIKeyEnv != "MARTLLM_API_KEY" || cp.SchemaMode != "json_schema" || ProfileFor(ml) != ProfileFrontier {
		t.Errorf("martllm preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(ml))
	}

	vo := Config{Provider: "voight"}
	cp, ok = vo.ActiveCustom()
	if !ok || cp.BaseURL != "https://gateway.voight.xyz/v1" || cp.Model != "qwen/qwen3.8-27b" || cp.APIKeyEnv != "VOIGHT_API_KEY" || cp.SchemaMode != "json_schema" || cp.ReasoningEffort != "none" || ProfileFor(vo) != ProfileFrontier {
		t.Errorf("voight preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(vo))
	}

	wr := Config{Provider: "worldrouter"}
	cp, ok = wr.ActiveCustom()
	if !ok || cp.BaseURL != "https://inference-api.worldrouter.ai/v1" || cp.Model != "claude-sonnet-4-6:value-lite" || cp.APIKeyEnv != "WORLDROUTER_API_KEY" || cp.SchemaMode != "json_object" || ProfileFor(wr) != ProfileFrontier {
		t.Errorf("worldrouter preset: %+v ok=%v profile=%v", cp, ok, ProfileFor(wr))
	}

	// A user custom provider of the same name always wins, wholesale —
	// no preset field leaks into it.
	c.Custom = map[string]CustomProvider{"testgw": {BaseURL: "https://mine/v1", Model: "my-model"}}
	cp, _ = c.ActiveCustom()
	if cp.BaseURL != "https://mine/v1" || cp.Model != "my-model" || cp.APIKeyEnv != "" || cp.PromptProfile != "" {
		t.Errorf("user entry must win over the preset: %+v", cp)
	}
	if ProfileFor(c) != ProfileSmall {
		t.Error("user entry without prompt_profile must not inherit the preset's tier")
	}

	// Env / routing overrides apply on top of a preset.
	t.Setenv("GORTEX_LLM_PROVIDER", "testgw")
	t.Setenv("GORTEX_LLM_MODEL", "env-model")
	t.Setenv("GORTEX_LLM_EFFORT", "high")
	c = Config{}.MergeEnv()
	cp, _ = c.ActiveCustom()
	if cp.Model != "env-model" || cp.ReasoningEffort != "high" || cp.BaseURL != "https://preset/v1" {
		t.Errorf("env overrides over preset: %+v", cp)
	}
	if got := c.WithModel("routed").ActiveModel(); got != "routed" {
		t.Errorf("WithModel over preset = %q want routed", got)
	}

	// A built-in name never resolves to a preset.
	if _, ok := (Config{Provider: "openai"}).ActiveCustom(); ok {
		t.Error("built-in provider must not resolve to a preset")
	}
}

// TestConfig_RequestyLegacyBlockEquivalence pins that configs written
// for the former requesty built-in resolve to the same endpoint, model,
// key env, effort, schema mode and prompt tier through the preset.
func TestConfig_RequestyLegacyBlockEquivalence(t *testing.T) {
	cases := []struct {
		name   string
		block  RemoteConfig
		url    string // base_url + "/chat/completions", as the built-in called it
		model  string
		keyEnv string
		effort string
	}{
		{"defaults", RemoteConfig{}, "https://router.requesty.ai/v1/chat/completions", "openai/gpt-4o-mini", "REQUESTY_API_KEY", ""},
		{"model and effort", RemoteConfig{Model: "anthropic/claude-sonnet-4-5", Effort: "high"}, "https://router.requesty.ai/v1/chat/completions", "anthropic/claude-sonnet-4-5", "REQUESTY_API_KEY", "high"},
		{"key env", RemoteConfig{APIKeyEnv: "MY_REQUESTY_KEY"}, "https://router.requesty.ai/v1/chat/completions", "openai/gpt-4o-mini", "MY_REQUESTY_KEY", ""},
		{"eu base with v1", RemoteConfig{BaseURL: "https://router.eu.requesty.ai/v1"}, "https://router.eu.requesty.ai/v1/chat/completions", "openai/gpt-4o-mini", "REQUESTY_API_KEY", ""},
		{"base without v1", RemoteConfig{BaseURL: "https://router.requesty.ai"}, "https://router.requesty.ai/v1/chat/completions", "openai/gpt-4o-mini", "REQUESTY_API_KEY", ""},
		{"base with v1 slash", RemoteConfig{BaseURL: "https://router.requesty.ai/v1/"}, "https://router.requesty.ai/v1/chat/completions", "openai/gpt-4o-mini", "REQUESTY_API_KEY", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{Provider: "requesty", Requesty: tc.block}.ApplyDefaults()
			cp, ok := c.ActiveCustom()
			if !ok {
				t.Fatal("requesty did not resolve")
			}
			if got := cp.BaseURL + "/chat/completions"; got != tc.url {
				t.Errorf("url=%q want %q", got, tc.url)
			}
			if cp.Model != tc.model || cp.APIKeyEnv != tc.keyEnv || cp.ReasoningEffort != tc.effort {
				t.Errorf("model=%q key=%q effort=%q, want %q %q %q", cp.Model, cp.APIKeyEnv, cp.ReasoningEffort, tc.model, tc.keyEnv, tc.effort)
			}
			if cp.SchemaMode != "json_schema" || ProfileFor(c) != ProfileFrontier || !c.IsEnabled() {
				t.Errorf("schema=%q profile=%v enabled=%v", cp.SchemaMode, ProfileFor(c), c.IsEnabled())
			}
		})
	}
}

// TestConfig_RequestyUserCustomWins pins the safety property: a user
// custom provider named requesty replaces both the preset and the legacy
// block.
func TestConfig_RequestyUserCustomWins(t *testing.T) {
	c := Config{
		Provider: "requesty",
		Requesty: RemoteConfig{Model: "legacy-model", BaseURL: "https://legacy.example"},
		Custom:   map[string]CustomProvider{"requesty": {BaseURL: "https://mine.example/v1", Model: "my-model"}},
	}
	cp, ok := c.ActiveCustom()
	if !ok || cp.BaseURL != "https://mine.example/v1" || cp.Model != "my-model" || cp.APIKeyEnv != "" {
		t.Errorf("user entry must win over preset and legacy block: %+v", cp)
	}
}

func TestXinduGroupModelOverride(t *testing.T) {
	base := Config{Provider: "xindu"}
	cp, ok := base.ActiveCustom()
	if !ok || cp.BaseURL != "https://xindu.xyz/v1" || cp.APIKeyEnv != "XINDU_API_KEY" ||
		cp.SchemaMode != "prompt" || cp.Model != "gpt-6.1-sol" || ProfileFor(base) != ProfileFrontier {
		t.Fatalf("unexpected Xindu preset: %+v", cp)
	}
	// A per-request choice in one group must not rewrite the shipped default.
	override := base.WithModel("group/model-id")
	selected, ok := override.ActiveCustom()
	if !ok || selected.Model != "group/model-id" || selected.APIKeyEnv != cp.APIKeyEnv ||
		selected.SchemaMode != "prompt" || base.ActiveModel() != cp.Model {
		t.Fatalf("unexpected group selection: %+v, default %q", selected, base.ActiveModel())
	}
}
