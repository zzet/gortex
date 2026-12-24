package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/llm"
)

func TestNew_UnknownProvider(t *testing.T) {
	if _, err := New(llm.Config{Provider: "bogus"}.ApplyDefaults()); err == nil {
		t.Fatal("expected error for an unknown provider")
	}
}

func TestNew_RetiredPresetNamesItsReplacement(t *testing.T) {
	_, err := New(llm.Config{Provider: "uberllm"}.ApplyDefaults())
	if err == nil || !strings.Contains(err.Error(), "martllm") || !strings.Contains(err.Error(), "upgrade-v0.64.15.md") {
		t.Fatalf("a removed preset must name its replacement and the upgrade guide, got %v", err)
	}
}

func TestNew_AnthropicMissingKey(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	if _, err := New(llm.Config{Provider: "anthropic"}.ApplyDefaults()); err == nil {
		t.Fatal("expected error when ANTHROPIC_API_KEY is unset")
	}
}

func TestNew_AnthropicOK(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	p, err := New(llm.Config{Provider: "anthropic"}.ApplyDefaults())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer p.Close()
	if p.Name() != "anthropic" {
		t.Errorf("Name()=%q want anthropic", p.Name())
	}
}

func TestNew_OpenAIOK(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "test-key")
	p, err := New(llm.Config{Provider: "openai"}.ApplyDefaults())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer p.Close()
	if p.Name() != "openai" {
		t.Errorf("Name()=%q want openai", p.Name())
	}
}

func TestNew_OllamaMissingModel(t *testing.T) {
	if _, err := New(llm.Config{Provider: "ollama"}.ApplyDefaults()); err == nil {
		t.Fatal("expected error when llm.ollama.model is unset")
	}
}

func TestNew_OllamaOK(t *testing.T) {
	cfg := llm.Config{Provider: "ollama", Ollama: llm.OllamaConfig{Model: "qwen2.5-coder:7b"}}.ApplyDefaults()
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer p.Close()
	if p.Name() != "ollama" {
		t.Errorf("Name()=%q want ollama", p.Name())
	}
}

func TestNew_ClaudeCLIMissingBinary(t *testing.T) {
	cfg := llm.Config{Provider: "claudecli", ClaudeCLI: llm.ClaudeCLIConfig{Binary: "definitely-not-on-path-claude-xyz"}}.ApplyDefaults()
	if _, err := New(cfg); err == nil {
		t.Fatal("expected error when claudecli binary is not on PATH")
	}
}

func TestNew_CodexMissingBinary(t *testing.T) {
	cfg := llm.Config{Provider: "codex", Codex: llm.CodexConfig{Binary: "definitely-not-on-path-codex-xyz"}}.ApplyDefaults()
	if _, err := New(cfg); err == nil {
		t.Fatal("expected error when codex binary is not on PATH")
	}
}

func TestNew_CodexOK(t *testing.T) {
	// Use a real binary that exists on every Unix to satisfy the PATH
	// lookup — the factory only verifies presence, it doesn't invoke it.
	bin := "/bin/echo"
	if _, err := os.Stat(bin); err != nil {
		t.Skip("/bin/echo not available — skipping codex factory test")
	}
	cfg := llm.Config{Provider: "codex", Codex: llm.CodexConfig{Binary: bin}}.ApplyDefaults()
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer p.Close()
	if p.Name() != "codex" {
		t.Errorf("Name()=%q want codex", p.Name())
	}
}

func TestNew_GeminiMissingKey(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	if _, err := New(llm.Config{Provider: "gemini"}.ApplyDefaults()); err == nil {
		t.Fatal("expected error when GEMINI_API_KEY is unset")
	}
}

func TestNew_GeminiOK(t *testing.T) {
	const answer = `{"tool":"final_answer","args":{"text":"done"}}`
	const keyEnv = "GORTEX_TEST_GEMINI_MOCK_KEY"
	t.Setenv(keyEnv, "local-test-key")
	t.Setenv("GORTEX_LLM_PROVIDER", "gemini")

	for _, tc := range []struct {
		name      string
		model     string
		envModel  string
		wantModel string
	}{
		{name: "default", wantModel: "gemini-3.8-flash"},
		{name: "configured model", model: "gemini-2.5-pro", wantModel: "gemini-2.5-pro"},
		{name: "environment override", model: "gemini-2.5-pro", envModel: "gemini-3.6-flash", wantModel: "gemini-3.6-flash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GORTEX_LLM_MODEL", tc.envModel)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wantPath := "/v1beta/models/" + tc.wantModel + ":generateContent"
				if r.Method != http.MethodPost || r.URL.Path != wantPath {
					t.Errorf("request = %s %s, want POST %s", r.Method, r.URL.Path, wantPath)
				}
				if r.Header.Get("x-goog-api-key") != "local-test-key" {
					t.Error("missing mock API key header")
				}

				var request struct {
					System     json.RawMessage            `json:"system_instruction"`
					Contents   []struct{ Role string }    `json:"contents"`
					Generation map[string]json.RawMessage `json:"generationConfig"`
					Tools      json.RawMessage            `json:"tools"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode mock request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if len(request.Contents) != 3 || request.Contents[0].Role != "user" ||
					request.Contents[1].Role != "model" || request.Contents[2].Role != "user" {
					t.Errorf("contents roles = %+v, want user, model, user", request.Contents)
				}
				if len(request.System) == 0 || len(request.Tools) != 0 {
					t.Error("want a system instruction and an emulated tool exchange")
				}
				if len(request.Generation) != 3 ||
					string(request.Generation["maxOutputTokens"]) != "256" ||
					string(request.Generation["responseMimeType"]) != `"application/json"` ||
					len(request.Generation["responseSchema"]) == 0 {
					t.Errorf("unexpected generation config: %v", request.Generation)
				}

				_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"{\"tool\":\"final_answer\",\"args\":{\"text\":\"done\"}}"}]}}]}`)
			}))
			defer srv.Close()

			cfg := llm.Config{Provider: "gemini", Gemini: llm.RemoteConfig{
				Model: tc.model, APIKeyEnv: keyEnv, BaseURL: srv.URL,
			}}.MergeEnv().ApplyDefaults()
			p, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			if p.Name() != "gemini" {
				t.Errorf("Name()=%q want gemini", p.Name())
			}
			resp, err := p.Complete(t.Context(), llm.CompletionRequest{
				Messages: []llm.Message{
					{Role: llm.RoleSystem, Content: "Use the tool result to answer."},
					{Role: llm.RoleUser, Content: "Find the definition."},
					{Role: llm.RoleAssistant, Content: `{"tool":"lookup","args":{}}`},
					{Role: llm.RoleTool, ToolName: "lookup", Content: `{"definition":"example"}`},
				},
				MaxTokens: 256,
				Shape:     llm.ShapeToolCall,
				Tools:     []llm.ToolSpec{{Name: "lookup"}, {Name: "final_answer"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if resp.Text != answer {
				t.Errorf("response = %q, want %q", resp.Text, answer)
			}
		})
	}
}

func TestNew_BedrockMissingModelID(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "k")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s")
	if _, err := New(llm.Config{Provider: "bedrock"}.ApplyDefaults()); err == nil {
		t.Fatal("expected error when llm.bedrock.model_id is unset")
	}
}

func TestNew_BedrockOK(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "k")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s")
	cfg := llm.Config{
		Provider: "bedrock",
		Bedrock:  llm.BedrockConfig{ModelID: "anthropic.claude-sonnet-4-20250514-v1:0"},
	}.ApplyDefaults()
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer p.Close()
	if p.Name() != "bedrock" {
		t.Errorf("Name()=%q want bedrock", p.Name())
	}
}

func TestNew_DeepSeekMissingKey(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "")
	if _, err := New(llm.Config{Provider: "deepseek"}.ApplyDefaults()); err == nil {
		t.Fatal("expected error when DEEPSEEK_API_KEY is unset")
	}
}

func TestNew_DeepSeekOK(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "k")
	p, err := New(llm.Config{Provider: "deepseek"}.ApplyDefaults())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer p.Close()
	if p.Name() != "deepseek" {
		t.Errorf("Name()=%q want deepseek", p.Name())
	}
}

func TestNew_RequestyMissingKey(t *testing.T) {
	t.Setenv("REQUESTY_API_KEY", "")
	if _, err := New(llm.Config{Provider: "requesty"}.ApplyDefaults()); err == nil {
		t.Fatal("expected error when REQUESTY_API_KEY is unset")
	}
}

func TestNew_RequestyOK(t *testing.T) {
	t.Setenv("REQUESTY_API_KEY", "k")
	p, err := New(llm.Config{Provider: "requesty"}.ApplyDefaults())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer p.Close()
	if p.Name() != "requesty" {
		t.Errorf("Name()=%q want requesty", p.Name())
	}
}

func TestNew_ClaudeCLIOK(t *testing.T) {
	// Use a real binary that exists on every Unix to satisfy the
	// PATH lookup — the factory only verifies presence, it doesn't
	// invoke the binary.
	bin := "/bin/echo"
	if _, err := os.Stat(bin); err != nil {
		t.Skip("/bin/echo not available — skipping claudecli factory test")
	}
	cfg := llm.Config{Provider: "claudecli", ClaudeCLI: llm.ClaudeCLIConfig{Binary: bin}}.ApplyDefaults()
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer p.Close()
	if p.Name() != "claudecli" {
		t.Errorf("Name()=%q want claudecli", p.Name())
	}
}

// TestNew_RequestyLegacyConfigWire pins the wire behaviour of a config
// written for the former requesty built-in: path, Bearer key, model,
// reasoning_effort and strict json_schema structured output.
func TestNew_RequestyLegacyConfigWire(t *testing.T) {
	for _, suffix := range []string{"", "/v1", "/v1/"} {
		t.Run("base"+suffix, func(t *testing.T) {
			var gotPath, gotAuth string
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotAuth = r.URL.Path, r.Header.Get("authorization")
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &body)
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"terms\":[\"jwt\"]}"}}]}`)
			}))
			defer srv.Close()

			t.Setenv("REQUESTY_API_KEY", "test-key")
			cfg := llm.Config{Provider: "requesty", Requesty: llm.RemoteConfig{ //nolint:staticcheck // pins the deprecated block

				Model: "openai/o4-mini", BaseURL: srv.URL + suffix, Effort: "high",
			}}.ApplyDefaults()
			p, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			if p.Name() != "requesty" {
				t.Errorf("Name()=%q want requesty", p.Name())
			}
			if _, err := p.Complete(context.Background(), llm.CompletionRequest{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: "Query: auth"}},
				Shape:    llm.ShapeExpandTerms,
			}); err != nil {
				t.Fatal(err)
			}
			if gotPath != "/v1/chat/completions" || gotAuth != "Bearer test-key" {
				t.Errorf("path=%q auth=%q", gotPath, gotAuth)
			}
			if body["model"] != "openai/o4-mini" || body["reasoning_effort"] != "high" {
				t.Errorf("model=%v reasoning_effort=%v", body["model"], body["reasoning_effort"])
			}
			if rf, _ := body["response_format"].(map[string]any); rf["type"] != "json_schema" {
				t.Errorf("response_format=%v want json_schema", body["response_format"])
			}
		})
	}
}
