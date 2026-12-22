package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/zzet/gortex/internal/llm"
)

type finalAnswerProvider struct{ text string }

func (p finalAnswerProvider) Name() string { return "final" }
func (p finalAnswerProvider) Close() error { return nil }
func (p finalAnswerProvider) Complete(context.Context, llm.CompletionRequest) (llm.CompletionResponse, error) {
	return llm.CompletionResponse{Text: p.text}, nil
}

func TestRun_EmptyFinalAnswerIsAnError(t *testing.T) {
	for name, raw := range map[string]string{
		"empty":      `{"tool":"final_answer","args":{"text":""}}`,
		"whitespace": `{"tool":"final_answer","args":{"text":"  \n\t"}}`,
		"no text":    `{"tool":"final_answer","args":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			ag, err := New(finalAnswerProvider{text: raw}, nil)
			if err != nil {
				t.Fatal(err)
			}
			answer, transcript, runErr := ag.Run(context.Background(), "", "what calls Foo?", 4)
			if !errors.Is(runErr, ErrEmptyFinalAnswer) {
				t.Fatalf("err=%v want ErrEmptyFinalAnswer", runErr)
			}
			if answer != "" {
				t.Errorf("answer=%q want empty", answer)
			}
			if len(transcript) != 1 || transcript[0].Kind != "final" {
				t.Errorf("transcript=%+v want the final step", transcript)
			}
		})
	}
}

func TestRun_NonEmptyFinalAnswerSucceeds(t *testing.T) {
	ag, err := New(finalAnswerProvider{text: `{"tool":"final_answer","args":{"text":"Foo is called by bar."}}`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	answer, _, runErr := ag.Run(context.Background(), "", "what calls Foo?", 4)
	if runErr != nil || answer != "Foo is called by bar." {
		t.Fatalf("answer=%q err=%v", answer, runErr)
	}
}
