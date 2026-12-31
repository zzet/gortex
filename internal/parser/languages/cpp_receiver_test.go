package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// Each member call says in what class its object is declared, or in what class the member is that
// it is made on. The comment behind it is that, or `?` where the declarations of the file don't say.
func TestCppMemberCallsRecordTheirReceiver(t *testing.T) {
	const src = `#include "batch.h"
static Store store;

struct Table::Rep {
  Batch block;
  Rep* next;
};

class Writer : public Base {
 public:
  void Run(Batch& batch, const ns::Options* options, Iter it) {
    batch.Put(1);                     // Batch
    options->Check();                 // ns Options
    it->Next();                       // ?
    store.Open();                     // Store
    this->Flush();                    // Writer
    block_.Add(1);                    // /block_.
    this->db_->Get();                 // /db_->
    (*options).Check();               // ns Options
    std::unique_ptr<Batch> owned(new Batch);
    owned->Put(1);                    // Batch
    owned.reset();                    // std unique_ptr
    std::vector<Batch> list;
    list.clear();                     // std vector
    list[0].Put(1);                   // ?
    Rep* r = rep_;
    r->block.Add(1);                  // Batch
    r->next->Add(1);                  // Rep
    options->env->Now();              // ns::Options/env->
    Log log(options);
    log.Write();                      // Log
    auto made = new Batch();
    made->Put(1);                     // Batch
    auto found = Find();
    found->Put(1);                    // ?
    Batch many[2];
    many->Put(1);                     // ?
    Batch** deep = nullptr;
    deep->Put(1);                     // ?
    {
      Log batch;
      batch.Write();                  // Log
    }
    batch.Put(1);                     // Batch
    for (const Batch& each : list) {
      each.Put(1);                    // Batch
    }
    auto run = [](Log& batch) {
      batch.Write();                  // Log
    };
    batch.Put(1);                     // Batch
    auto [batch2, log2] = Pair();
    log2.Write();                     // ?
  }

 private:
  Batch block_;
  std::shared_ptr<DB> db_;
  int count_, *pointer_;
#ifdef EXTRA
  Log extra_, *other_;
#endif
  std::string name_;
  Batch Copy() const;
};
`
	res, err := NewCppExtractor().Extract("w.cc", []byte(src))
	require.NoError(t, err)
	want, got := map[int]string{}, map[int]string{}
	for i, line := range strings.Split(src, "\n") {
		if _, receiver, ok := strings.Cut(line, "// "); ok {
			want[i+1] = receiver
		}
	}
	for _, e := range res.Edges {
		if e.Kind != graph.EdgeCalls || !strings.HasPrefix(e.To, "unresolved::*.") {
			continue
		}
		receiver := "?"
		for _, key := range []string{"receiver_scope", "receiver_type", "cpp_receiver"} {
			if v, _ := e.Meta[key].(string); v != "" {
				receiver = strings.TrimSpace(strings.TrimPrefix(receiver, "?") + " " + v)
			}
		}
		got[e.Line] = receiver
	}
	require.Equal(t, want, got)
	members := fmt.Sprint(cppNodeByID(res)["w.cc::Writer"].Meta["cpp_member_types"])
	require.Equal(t, "block_.Batch,db_.std::shared_ptr,db_->DB,extra_.Log,other_->Log,name_.std::string", members)
}
