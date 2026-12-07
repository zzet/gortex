package search

import (
	"reflect"
	"testing"
)

func TestFTSBuildMatchesTokenizedInitialFilterCompatibility(t *testing.T) {
	rows := []FTSRankRow{
		{Rowid: 30, NodeID: "drop", RepoPrefix: "other", Tokens: "sample", TokenCount: 1},
		{Rowid: 10, NodeID: "unscoped", Tokens: "sam sampler Sea z", TokenCount: 99},
		{Rowid: 20, NodeID: "keep", RepoPrefix: "keep", Tokens: "xeno sample same s"},
		{Rowid: 15, NodeID: "unrelated", RepoPrefix: "keep", Tokens: "other"},
	}
	terms := []string{"sam", "s", "sam", "x"}
	wantRows := []ftsMatchRow{
		{rowid: 10, nodeID: "unscoped", freq: []float64{2, 3, 2, 0}, size: 99},
		{rowid: 20, nodeID: "keep", freq: []float64{2, 3, 2, 1}, size: 4},
	}

	t.Run("pretokenized", func(t *testing.T) {
		tokens := [][]string{
			{"sample"},
			{"sam", "sampler", "sea", "z", ""},
			{"xeno", "sample", "same", "s"},
			{"other", ""},
		}
		got := ftsBuildMatchesTokenized(rows, tokens, terms, []string{"keep"})
		if !got.exact {
			t.Fatal("pretokenized match was inexact")
		}
		if !reflect.DeepEqual(got.rows, wantRows) {
			t.Fatalf("rows = %#v, want %#v", got.rows, wantRows)
		}
	})

	t.Run("raw", func(t *testing.T) {
		got := ftsBuildMatches(rows, terms, []string{"keep"})
		if !got.exact {
			t.Fatal("raw match was inexact")
		}
		if !reflect.DeepEqual(got.rows, wantRows) {
			t.Fatalf("rows = %#v, want %#v", got.rows, wantRows)
		}
	})
}

func TestFTSBuildMatchesEmptyPrefixCompatibility(t *testing.T) {
	rows := []FTSRankRow{{Rowid: 2, NodeID: "match", Tokens: "anything sample"}}
	terms := []string{"", "sam", ""}

	for _, tc := range []struct {
		name   string
		tokens [][]string
		want   []ftsMatchRow
	}{
		{
			name:   "pretokenized",
			tokens: [][]string{{"", "anything", "sample"}},
			want:   []ftsMatchRow{{rowid: 2, nodeID: "match", freq: []float64{3, 1, 3}, size: 3}},
		},
		{
			name: "raw",
			want: []ftsMatchRow{{rowid: 2, nodeID: "match", freq: []float64{2, 1, 2}, size: 2}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ftsBuildMatchesTokenized(rows, tc.tokens, terms, nil)
			if !got.exact {
				t.Fatal("match was inexact")
			}
			if !reflect.DeepEqual(got.rows, tc.want) {
				t.Fatalf("rows = %#v, want %#v", got.rows, tc.want)
			}
		})
	}
}

func TestFTSBuildMatchesRawUnicodeFallsBack(t *testing.T) {
	got := ftsBuildMatches([]FTSRankRow{{Tokens: "sample café"}}, []string{"sam", "x"}, nil)
	if got.exact {
		t.Fatal("raw non-ASCII tokens unexpectedly matched exactly")
	}
	if len(got.rows) != 0 {
		t.Fatalf("raw fallback rows = %#v, want none", got.rows)
	}
}
