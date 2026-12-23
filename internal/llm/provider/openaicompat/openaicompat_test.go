package openaicompat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/llm"
)

// newTestClient wires a Client at a test server with the given mode.
func newTestClient(url string, mode SchemaMode) *Client {
	return &Client{
		ProviderID: "custom",
		Tag:        "custom:test",
		Model:      "m",
		URL:        url + "/v1/chat/completions",
		Headers:    map[string]string{"authorization": "Bearer k"},
		HTTPClient: http.DefaultClient,
		SchemaMode: mode,
	}
}

func TestComplete_JSONObjectModeExtractsFromChattyReply(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		// A chatty reply that wraps the JSON in prose + a markdown fence
		// — the json_object / prompt-rider path must still recover it.
		content := "Sure!\n```json\n{\"terms\":[\"jwt\"]}\n```"
		reply, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
		})
		_, _ = w.Write(reply)
	}))
	defer srv.Close()

	p := newTestClient(srv.URL, SchemaJSONObject)
	resp, err := p.Complete(context.Background(), llm.CompletionRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "Query: auth"}},
		Shape:    llm.ShapeExpandTerms,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != `{"terms":["jwt"]}` {
		t.Errorf("text=%q want the extracted JSON object", resp.Text)
	}
	rf, ok := gotBody["response_format"].(map[string]any)
	if !ok || rf["type"] != "json_object" {
		t.Errorf("json_object mode must send response_format type=json_object, got %v", gotBody["response_format"])
	}
	// The schema rider must ride on the prompt, not response_format.
	msgs := gotBody["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)["content"].(string)
	if !strings.Contains(last, "JSON Schema") {
		t.Errorf("expected a schema rider appended to the last message, got %q", last)
	}
}

func TestComplete_PromptOnlyModeSendsNoResponseFormat(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"order\":[\"a\"]}"}}]}`)
	}))
	defer srv.Close()

	p := newTestClient(srv.URL, SchemaPromptOnly)
	resp, err := p.Complete(context.Background(), llm.CompletionRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "rank these"}},
		Shape:    llm.ShapeRerankOrder,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != `{"order":["a"]}` {
		t.Errorf("text=%q", resp.Text)
	}
	if _, ok := gotBody["response_format"]; ok {
		t.Error("prompt-only mode must not send response_format")
	}
}

func TestComplete_HonoursCustomTokenFieldTemperatureEffortExtraBody(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("api-key") != "secret" {
			t.Errorf("api-key header=%q", r.Header.Get("api-key"))
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()

	temp := 0.2
	p := &Client{
		ProviderID:      "custom",
		Tag:             "custom:test",
		Model:           "m",
		URL:             srv.URL + "/v1/chat/completions",
		Headers:         map[string]string{"api-key": "secret"},
		HTTPClient:      http.DefaultClient,
		SchemaMode:      SchemaPromptOnly,
		MaxTokensField:  "max_tokens",
		Temperature:     &temp,
		ReasoningEffort: "high",
		ExtraBody:       map[string]any{"provider": map[string]any{"order": []any{"groq"}}},
	}
	if _, err := p.Complete(context.Background(), llm.CompletionRequest{
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		MaxTokens: 128,
	}); err != nil {
		t.Fatal(err)
	}
	if gotBody["max_tokens"] != float64(128) {
		t.Errorf("expected legacy max_tokens=128, got %v (max_completion_tokens=%v)", gotBody["max_tokens"], gotBody["max_completion_tokens"])
	}
	if gotBody["temperature"] != 0.2 {
		t.Errorf("temperature=%v want 0.2", gotBody["temperature"])
	}
	if gotBody["reasoning_effort"] != "high" {
		t.Errorf("reasoning_effort=%v want high", gotBody["reasoning_effort"])
	}
	if _, ok := gotBody["provider"]; !ok {
		t.Error("ExtraBody fields must be merged into the request body")
	}
}

func TestName_FallsBackToTag(t *testing.T) {
	c := &Client{Tag: "custom:foo"}
	if c.Name() != "custom:foo" {
		t.Errorf("Name()=%q want the Tag fallback", c.Name())
	}
	c.ProviderID = "custom"
	if c.Name() != "custom" {
		t.Errorf("Name()=%q want ProviderID", c.Name())
	}
}

func TestWithSchemaRider_AppendsTrailingUserTurnAfterAssistant(t *testing.T) {
	in := []llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		{Role: llm.RoleAssistant, Content: "prior"},
	}
	out := withSchemaRider(in, llm.ShapeExpandTerms, nil)
	if len(out) != 3 {
		t.Fatalf("expected a trailing user turn appended, got %d messages", len(out))
	}
	if out[2].Role != llm.RoleUser || !strings.Contains(out[2].Content, "JSON Schema") {
		t.Errorf("trailing turn = %+v", out[2])
	}
	// The original slice must be untouched.
	if len(in) != 2 {
		t.Error("withSchemaRider mutated its input")
	}
}

func TestComplete_HandlesNonJSONAndTopLevelGatewayErrors(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		contentTyp string
		body       string
		wantSubstr []string
	}{
		{
			name:       "401 top-level error envelope",
			status:     http.StatusUnauthorized,
			contentTyp: "application/json",
			body:       `{"code":"API_KEY_REQUIRED","message":"Missing or invalid key"}`,
			wantSubstr: []string{"status 401", "API_KEY_REQUIRED", "Missing or invalid key"},
		},
		{
			name:       "402 billing pending top-level",
			status:     http.StatusPaymentRequired,
			contentTyp: "application/json",
			body:       `{"code":"billing_payment_pending","message":"Payment pending"}`,
			wantSubstr: []string{"status 402", "billing_payment_pending", "Payment pending"},
		},
		{
			name:       "403 nested code without type",
			status:     http.StatusForbidden,
			contentTyp: "application/json",
			body:       `{"error":{"code":"INSUFFICIENT_BALANCE","message":"Group balance exhausted"}}`,
			wantSubstr: []string{"status 403", "INSUFFICIENT_BALANCE", "Group balance exhausted"},
		},
		{
			name:       "404 model_not_found",
			status:     http.StatusNotFound,
			contentTyp: "application/json",
			body:       `{"error":{"code":"model_not_found","message":"Model not in group"}}`,
			wantSubstr: []string{"status 404", "model_not_found", "Model not in group"},
		},
		{
			name:       "429 rate limited non-JSON",
			status:     http.StatusTooManyRequests,
			contentTyp: "text/plain",
			body:       `rate limit exceeded`,
			wantSubstr: []string{"API error (status 429)", "rate limit exceeded"},
		},
		{
			name:       "502 HTML gateway proxy error",
			status:     http.StatusBadGateway,
			contentTyp: "text/html",
			body:       `<html><body><h1>502 Bad Gateway</h1></body></html>`,
			wantSubstr: []string{"API error (status 502)", "502 Bad Gateway"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentTyp)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			p := newTestClient(srv.URL, SchemaPromptOnly)
			_, err := p.Complete(context.Background(), llm.CompletionRequest{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: "ping"}},
			})
			if err == nil {
				t.Fatalf("expected error for status %d", tc.status)
			}
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q missing %q", err.Error(), sub)
				}
			}
			if strings.Contains(err.Error(), "decode response") {
				t.Errorf("non-200 response must report API error rather than JSON decode error: %v", err)
			}
		})
	}
}

func TestComplete_ReportsErrorInOKResponse(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "numeric code",
			body: `{"error":{"code":502,"message":"Provider disconnected"}}`,
			want: "API error (status 200): 502: Provider disconnected",
		},
		{
			name: "string code",
			body: `{"error":{"code":"server_error","message":"Provider disconnected"}}`,
			want: "API error (status 200): server_error: Provider disconnected",
		},
		{
			name: "error on a partial choice",
			body: `{"choices":[{"finish_reason":"error","error":{"code":502,"message":"Provider disconnected"},"message":{"content":"Partial"}}]}`,
			want: "API error (status 200): 502: Provider disconnected",
		},
		{
			name: "top-level error next to a partial choice",
			body: `{"error":{"code":502,"message":"Provider disconnected"},"choices":[{"message":{"content":"Partial"}}]}`,
			want: "API error (status 200): 502: Provider disconnected",
		},
		{
			name: "error as a string",
			body: `{"error":"Provider disconnected"}`,
			want: "API error (status 200): Provider disconnected",
		},
		{
			name: "zero code with a message",
			body: `{"error":{"code":0,"message":"Provider disconnected"}}`,
			want: "API error (status 200): 0: Provider disconnected",
		},
		{
			name: "zero code with a type",
			body: `{"error":{"code":0,"type":"server_error"}}`,
			want: "API error (status 200): server_error",
		},
		{
			name: "top-level zero code next to an error on the choice",
			body: `{"error":{"code":0},"choices":[{"error":{"code":502,"message":"Provider disconnected"},"message":{"content":"Partial"}}]}`,
			want: "API error (status 200): 502: Provider disconnected",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			p := newTestClient(srv.URL, SchemaPromptOnly)
			res, err := p.Complete(context.Background(), llm.CompletionRequest{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: "ping"}},
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got text %q, error %v; want error with %q", res.Text, err, tc.want)
			}
			if calls != 1 {
				t.Errorf("calls = %d, want 1 (a reported error is not a hollow 200)", calls)
			}
		})
	}
}

func TestComplete_NumericCodeNextToReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"message":"success","error":null,"choices":[{"finish_reason":"stop","message":{"content":"pong"}}]}`)
	}))
	defer srv.Close()

	p := newTestClient(srv.URL, SchemaPromptOnly)
	res, err := p.Complete(context.Background(), llm.CompletionRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "ping"}},
	})
	if err != nil || res.Text != "pong" {
		t.Fatalf("got text %q, error %v; want the reply", res.Text, err)
	}
}

func TestComplete_ZeroErrorCodeWithoutMessage(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantText  string
		wantErr   string
		wantCalls int
	}{
		{
			name:      "number next to a reply",
			status:    http.StatusOK,
			body:      `{"error":{"code":0},"choices":[{"message":{"content":"pong"}}]}`,
			wantText:  "pong",
			wantCalls: 1,
		},
		{
			name:      "string next to a reply",
			status:    http.StatusOK,
			body:      `{"error":{"code":"0","message":""},"choices":[{"message":{"content":"pong"}}]}`,
			wantText:  "pong",
			wantCalls: 1,
		},
		{
			name:      "on the choice",
			status:    http.StatusOK,
			body:      `{"choices":[{"error":{"code":0},"message":{"content":"pong"}}]}`,
			wantText:  "pong",
			wantCalls: 1,
		},
		{
			name:      "no choices is a hollow 200",
			status:    http.StatusOK,
			body:      `{"error":{"code":0}}`,
			wantErr:   "empty completion after 3 attempts",
			wantCalls: 3,
		},
		{
			name:      "error status is still an error",
			status:    http.StatusBadGateway,
			body:      `{"error":{"code":0},"choices":[{"message":{"content":"pong"}}]}`,
			wantErr:   "API error (status 502): 0",
			wantCalls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			p := newTestClient(srv.URL, SchemaPromptOnly)
			res, err := p.Complete(context.Background(), llm.CompletionRequest{
				Messages: []llm.Message{{Role: llm.RoleUser, Content: "ping"}},
			})
			if tc.wantErr == "" && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("error = %v, want %q", err, tc.wantErr)
			}
			if res.Text != tc.wantText {
				t.Errorf("text = %q, want %q", res.Text, tc.wantText)
			}
			if calls != tc.wantCalls {
				t.Errorf("calls = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestComplete_NumericCodeInErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"error":{"code":402,"message":"Insufficient credits"}}`)
	}))
	defer srv.Close()

	p := newTestClient(srv.URL, SchemaPromptOnly)
	_, err := p.Complete(context.Background(), llm.CompletionRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "ping"}},
	})
	want := "API error (status 402): 402: Insufficient credits"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %v, want %q", err, want)
	}
}

func TestComplete_FinishReasonLengthPolicy(t *testing.T) {
	t.Run("structured partial reply is rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"length","message":{"content":"{\"terms\":[\"half"}}],"usage":{"prompt_tokens":10,"completion_tokens":64}}`)
		}))
		defer srv.Close()

		p := newTestClient(srv.URL, SchemaPromptOnly)
		_, err := p.Complete(context.Background(), llm.CompletionRequest{
			Messages:  []llm.Message{{Role: llm.RoleUser, Content: "expand"}},
			Shape:     llm.ShapeExpandTerms,
			MaxTokens: 64,
		})
		if err == nil || !strings.Contains(err.Error(), "finish_reason=length") {
			t.Fatalf("expected truncation error on structured finish_reason=length, got %v", err)
		}
	})

	t.Run("freeform empty reply fails without hollow retries", func(t *testing.T) {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"length","message":{"content":""}}],"usage":{"prompt_tokens":10,"completion_tokens":64}}`)
		}))
		defer srv.Close()

		p := newTestClient(srv.URL, SchemaPromptOnly)
		_, err := p.Complete(context.Background(), llm.CompletionRequest{
			Messages:  []llm.Message{{Role: llm.RoleUser, Content: "explain"}},
			Shape:     llm.ShapeFreeform,
			MaxTokens: 64,
		})
		if err == nil || !strings.Contains(err.Error(), "finish_reason=length") {
			t.Fatalf("expected truncation error on empty freeform finish_reason=length, got %v", err)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want 1 (empty finish_reason=length must fail terminally without hollow retries)", calls)
		}
	})

	t.Run("freeform partial prose is returned", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"length","message":{"content":"Partial prose answer that hit the cap"}}],"usage":{"prompt_tokens":10,"completion_tokens":64}}`)
		}))
		defer srv.Close()

		p := newTestClient(srv.URL, SchemaPromptOnly)
		res, err := p.Complete(context.Background(), llm.CompletionRequest{
			Messages:  []llm.Message{{Role: llm.RoleUser, Content: "explain"}},
			Shape:     llm.ShapeFreeform,
			MaxTokens: 64,
		})
		if err != nil {
			t.Fatalf("expected freeform partial content to succeed, got %v", err)
		}
		if res.Text != "Partial prose answer that hit the cap" {
			t.Fatalf("res.Text = %q", res.Text)
		}
	})
}
