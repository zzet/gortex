package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func TestObjCBallerinaRaku_StartLineAfterBlankLines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		extract parser.Extractor
		file    string
		src     string
		start   map[string]int
		imports []int
	}{
		{
			name:    "objc",
			extract: NewObjCExtractor(),
			file:    "Vault.m",
			src: `#import <Foundation/Foundation.h>

#import "Vault.h"


typedef NS_ENUM(NSInteger, VaultState) { VaultStateOpen };

@protocol Locking
- (void)lock;
@end


@interface Safe : NSObject

@property (nonatomic) NSInteger amount;
@end

@implementation Safe

- (void)deposit {
    self.amount += 1;
}
@end

static int limit(void) {
    return 1;
}
`,
			start:   map[string]int{"VaultState": 6, "Locking": 8, "Safe": 13, "amount": 15, "deposit": 20, "limit": 25},
			imports: []int{3, 1},
		},
		{
			name:    "ballerina",
			extract: NewBallerinaExtractor(),
			file:    "vault.bal",
			src: `// Vault

import ballerina/http;


type Entry record {
    int amount;
};

public function deposit() {
}
`,
			start:   map[string]int{"Entry": 6, "deposit": 10},
			imports: []int{3},
		},
		{
			name:    "raku",
			extract: NewRakuExtractor(),
			file:    "Vault.rakumod",
			src: `# Vault

use JSON::Fast;


class Vault {
    has $.amount;

    method deposit() {
    }
}

sub limit() {
}
`,
			start:   map[string]int{"Vault": 6, "deposit": 9, "limit": 13},
			imports: []int{3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.extract.Extract(tc.file, []byte(tc.src))
			require.NoError(t, err)

			start := map[string]int{}
			for _, n := range res.Nodes {
				if _, ok := tc.start[n.Name]; ok && n.Kind != graph.KindFile {
					start[n.Name] = n.StartLine
				}
			}
			assert.Equal(t, tc.start, start)

			var imports []int
			for _, e := range res.Edges {
				if e.Kind == graph.EdgeImports {
					imports = append(imports, e.Line)
				}
			}
			assert.Equal(t, tc.imports, imports)
		})
	}
}
