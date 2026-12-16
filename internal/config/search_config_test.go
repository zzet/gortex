package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestEffectiveKeywordSoupRewrite(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", KeywordSoupSplit},
		{"split", KeywordSoupSplit},
		{"SPLIT", KeywordSoupSplit},
		{" split ", KeywordSoupSplit},
		{"nudge", KeywordSoupNudge},
		{"Nudge", KeywordSoupNudge},
		{"off", KeywordSoupOff},
		{"OFF", KeywordSoupOff},
		{"bogus", KeywordSoupSplit}, // unknown folds to the safe default
	}
	for _, tc := range cases {
		got := SearchConfig{KeywordSoupRewrite: tc.in}.EffectiveKeywordSoupRewrite()
		if got != tc.want {
			t.Errorf("EffectiveKeywordSoupRewrite(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDefaultSkipSearch_KeepsProseDropsCodeBlocks(t *testing.T) {
	rules := DefaultSkipSearch()
	// The noisy markdown code-block `variable` nodes are still skipped.
	if !ShouldSkipSearch(rules, "markdown", "variable") {
		t.Error("markdown variable (code-block) nodes should still be skipped from search")
	}
	// The new KindDoc prose-section nodes must NOT be skipped -- they
	// are the searchable documentation corpus.
	if ShouldSkipSearch(rules, "markdown", "doc") {
		t.Error("markdown doc (prose-section) nodes must stay IN the search index")
	}
}

func TestIndexProseEnabled(t *testing.T) {
	// Unset (nil pointer) defaults to enabled.
	if !(SearchConfig{}).IndexProseEnabled() {
		t.Error("IndexProse should default to enabled when unset")
	}
	on, off := true, false
	if !(SearchConfig{IndexProse: &on}).IndexProseEnabled() {
		t.Error("IndexProse:true should be enabled")
	}
	if (SearchConfig{IndexProse: &off}).IndexProseEnabled() {
		t.Error("IndexProse:false should be disabled")
	}
}

func TestEquivalenceClassesEnabled(t *testing.T) {
	if !(SearchConfig{}).EquivalenceClassesEnabled() {
		t.Error("EquivalenceClasses should default to enabled when unset")
	}
	off := false
	if (SearchConfig{EquivalenceClasses: &off}).EquivalenceClassesEnabled() {
		t.Error("EquivalenceClasses:false should be disabled")
	}
}

func TestDefault_IndexProseOn(t *testing.T) {
	// config.Default() must seed Index.IndexProse true so non-manager
	// callers (single-shot CLI paths) index prose by default.
	if !Default().Index.IndexProse {
		t.Error("Default().Index.IndexProse should be true")
	}
}

func TestSearchConfig_RerankEmbedderPolicy(t *testing.T) {
	on, off := true, false
	cases := []struct {
		name              string
		rerankEmbedder    *bool
		embeddingsEnabled bool
		wantEnabled       bool
		wantDownload      bool
		wantReason        string
	}{
		{
			name:              "unset_embeddings_disabled",
			rerankEmbedder:    nil,
			embeddingsEnabled: false,
			wantEnabled:       true,
			wantDownload:      false,
			wantReason:        "",
		},
		{
			name:              "unset_embeddings_enabled",
			rerankEmbedder:    nil,
			embeddingsEnabled: true,
			wantEnabled:       true,
			wantDownload:      true,
			wantReason:        "embeddings enabled",
		},
		{
			name:              "true_embeddings_disabled",
			rerankEmbedder:    &on,
			embeddingsEnabled: false,
			wantEnabled:       true,
			wantDownload:      true,
			wantReason:        "search.rerank_embedder: true",
		},
		{
			name:              "true_embeddings_enabled",
			rerankEmbedder:    &on,
			embeddingsEnabled: true,
			wantEnabled:       true,
			wantDownload:      true,
			wantReason:        "search.rerank_embedder: true",
		},
		{
			name:              "false_embeddings_disabled",
			rerankEmbedder:    &off,
			embeddingsEnabled: false,
			wantEnabled:       false,
			wantDownload:      false,
			wantReason:        "",
		},
		{
			name:              "false_embeddings_enabled",
			rerankEmbedder:    &off,
			embeddingsEnabled: true,
			wantEnabled:       false,
			wantDownload:      false,
			wantReason:        "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := SearchConfig{RerankEmbedder: tc.rerankEmbedder}
			if got := sc.RerankEmbedderEnabled(); got != tc.wantEnabled {
				t.Errorf("RerankEmbedderEnabled() = %v, want %v", got, tc.wantEnabled)
			}
			gotDownload, gotReason := sc.RerankEmbedderDownloadAllowed(tc.embeddingsEnabled)
			if gotDownload != tc.wantDownload || gotReason != tc.wantReason {
				t.Errorf("RerankEmbedderDownloadAllowed(%v) = (%v, %q), want (%v, %q)",
					tc.embeddingsEnabled, gotDownload, gotReason, tc.wantDownload, tc.wantReason)
			}
		})
	}
}

func TestSearchConfig_RerankEmbedderTriStateLoadAndYAML(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		cfg, err := Load(writeConfig(t, "search:\n  keyword_soup_rewrite: split\n"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Search.RerankEmbedder != nil {
			t.Fatalf("RerankEmbedder = %v, want nil", *cfg.Search.RerankEmbedder)
		}
		raw, err := yaml.Marshal(cfg.Search)
		if err != nil {
			t.Fatalf("yaml.Marshal: %v", err)
		}
		var roundTrip SearchConfig
		if err := yaml.Unmarshal(raw, &roundTrip); err != nil {
			t.Fatalf("yaml.Unmarshal: %v", err)
		}
		if roundTrip.RerankEmbedder != nil {
			t.Fatalf("round-trip RerankEmbedder = %v, want nil", *roundTrip.RerankEmbedder)
		}
	})

	for _, want := range []bool{true, false} {
		name := "true"
		content := "search:\n  rerank_embedder: true\n"
		if !want {
			name = "false"
			content = "search:\n  rerank_embedder: false\n"
		}
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, content))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Search.RerankEmbedder == nil || *cfg.Search.RerankEmbedder != want {
				t.Fatalf("RerankEmbedder = %v, want %v", cfg.Search.RerankEmbedder, want)
			}
			raw, err := yaml.Marshal(cfg.Search)
			if err != nil {
				t.Fatalf("yaml.Marshal: %v", err)
			}
			var roundTrip SearchConfig
			if err := yaml.Unmarshal(raw, &roundTrip); err != nil {
				t.Fatalf("yaml.Unmarshal: %v", err)
			}
			if roundTrip.RerankEmbedder == nil || *roundTrip.RerankEmbedder != want {
				t.Fatalf("round-trip RerankEmbedder = %v, want %v", roundTrip.RerankEmbedder, want)
			}
		})
	}
}
