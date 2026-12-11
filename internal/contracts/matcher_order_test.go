package contracts

import (
	"fmt"
	"reflect"
	"testing"
)

// TestMatchOrderIsDeterministic: the orphan lists come out in one order on
// every call. Match buckets contracts in maps, and a caller that shows a capped
// prefix of the orphans (the end-of-turn hook briefing does) showed a different
// subset each time, which read as new findings when nothing had changed.
func TestMatchOrderIsDeterministic(t *testing.T) {
	reg := NewRegistry()
	for i := range 40 {
		repo := fmt.Sprintf("svc-%d", i%5)
		reg.Add(Contract{
			ID:         fmt.Sprintf("env::VAR_%02d", i),
			Type:       ContractEnv,
			Role:       RoleConsumer,
			SymbolID:   fmt.Sprintf("%s::read%d", repo, i),
			FilePath:   fmt.Sprintf("config_%d.go", i),
			Line:       i + 1,
			RepoPrefix: repo,
		})
		reg.Add(Contract{
			ID:         fmt.Sprintf("http::GET::/api/ghost/%02d", i),
			Type:       ContractHTTP,
			Role:       RoleProvider,
			SymbolID:   fmt.Sprintf("%s::serve%d", repo, i),
			FilePath:   fmt.Sprintf("api_%d.go", i),
			Line:       i + 1,
			RepoPrefix: repo,
		})
	}

	first := Match(reg)
	if len(first.OrphanConsumers) != 40 || len(first.OrphanProviders) != 40 {
		t.Fatalf("fixture: %d orphan consumers, %d orphan providers; want 40 each",
			len(first.OrphanConsumers), len(first.OrphanProviders))
	}
	for i := range 20 {
		again := Match(reg)
		if !reflect.DeepEqual(again.OrphanConsumers, first.OrphanConsumers) {
			t.Fatalf("call %d returned the orphan consumers in another order", i+2)
		}
		if !reflect.DeepEqual(again.OrphanProviders, first.OrphanProviders) {
			t.Fatalf("call %d returned the orphan providers in another order", i+2)
		}
	}
	for i := 1; i < len(first.OrphanConsumers); i++ {
		if first.OrphanConsumers[i-1].ID > first.OrphanConsumers[i].ID {
			t.Fatalf("orphan consumers are not ordered by ID: %q before %q",
				first.OrphanConsumers[i-1].ID, first.OrphanConsumers[i].ID)
		}
	}
}
