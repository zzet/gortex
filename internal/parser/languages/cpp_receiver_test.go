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
  Batch& Find();
  Stats own;
  const Batch& Find() const;
};

struct Mask {
  Mask operator|(const Mask& other) const;
  Log* operator-() const;
  friend EXPORT auto operator&(const Mask& a, const Mask& b) -> Log* { return nullptr; }
  friend Log operator+(int a, const Mask& b);
  EXPORT auto First(int i) const noexcept -> const Log& { return logs; }
  auto Own() -> ns::Log* const;
  auto Kind() -> decltype(1);
};
alignas(64) EXPORT constexpr Mask masks = {};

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
    list[0].Put(1);                   // Batch
    Rep* r = rep_;
    r->block.Add(1);                  // Batch
    r->next->Add(1);                  // Rep
    options->env->Now();              // ns::Options/env->
    r->next->block.Add(1);            // Batch
    options->cursor()->key().Size();  // ns::Options/cursor()->/key().
    plain_[0].own.Add(1);             // /plain_[]./own.
    logs_[0]->Write();                // /logs_[]->
    guarded_.Put(1);                  // /guarded_.
    batch.Copy().Put(1);              // Batch/Copy().
    Copy().Put(1);                    // /Copy().
    this->Last()->Put(1);             // /Last()->
    Env::Default()->Now();            // Env/Default()->
    Build<Batch>().Put(1);            // ?
    r->Find().Put(1);                 // Batch
    Log log(options);
    log.Write();                      // Log
    auto table = Table(4);
    table.Insert(1);                  // SkipList
    Table other_table(4);
    other_table.Insert(1);            // SkipList
    auto lines = Lines(2);
    lines[0].Write();                 // Log
    typedef ns::Counter<int> Counts;
    auto counts = Counts{};
    counts.Add(1);                    // ns Counter
    auto writer = db::Writer(1);
    writer.Flush();                   // db Writer
    auto called = MakeWriter(1);
    called.Flush();                   // /MakeWriter().
    auto made = new Batch();
    made->Put(1);                     // Batch
    auto found = Find();
    found->Put(1);                    // /Find()->
    const auto& kept = r->block;
    kept.Put(1);                      // Batch
    auto env = options->env;
    env->Now();                       // ns::Options/env->
    auto* next = r->next;
    next->block.Put(1);               // Batch
    auto& same = kept;
    same.Put(1);                      // Batch
    auto self = this;
    self->Flush();                    // Writer
    static_cast<Log&>(batch).Write(); // Log
    static_cast<const ns::Log*>(line)->Write(); // ns Log
    static_cast<Log*>(line)->out.Put(1); // Log/out.
    static_cast<Handle>(line)->Put(1); // ?
    auto chosen = it ? batch : kept;
    chosen.Put(1);                    // ?
    Batch many[2];
    many->Put(1);                     // ?
    r[0].own.Add(1);                  // Stats
    ns::Log* line = Open();
    line[1].Write();                  // ns Log
    many[1].Put(1);                   // Batch
    Batch** deep = nullptr;
    deep->Put(1);                     // ?
    (*deep)->Put(1);                  // Batch
    const std::vector<Batch*>& files = Files();
    files[0]->Put(1);                 // Batch
    files.front()->Put(1);            // Batch
    files.size();                     // std vector
    std::vector<std::pair<int, const Batch*>> marks[2];
    marks[1][0].second->Put(1);       // Batch
    std::vector<std::unique_ptr<Batch>>* all = nullptr;
    (*all)[0]->Put(1);                // Batch
    all->back()->Put(1);              // Batch
    std::map<std::string, Batch*> named;
    named["a"]->Put(1);               // Batch
    named.at("a")->Put(1);            // Batch
    for (const auto& kvp : named) {
      kvp.second->Put(1);             // Batch
      kvp.first.size();               // std string
    }
    for (auto& [key, value] : named) {
      value->Put(1);                  // Batch
    }
    for (auto* one : files) {
      one->Put(1);                    // Batch
    }
    for (const auto& line : lines_) {
      line.Write();                   // /lines_{}.
    }
    lines_[0].Write();                // /lines_[].
    lines_.back().Write();            // /lines_./back().
    Queue queue;
    queue.front().Put(1);             // Queue/front().
    queue[0].Put(1);                  // ?
    mine::vector<Batch> own;
    own[0].Put(1);                    // ?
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
    const auto* kept_block = &r->block;
    kept_block->Put(1);               // Batch
    auto mine_too = &named["a"];
    mine_too->reset();                // ?
    const auto* mask = &masks;
    mask->Kind();                     // Mask
    mask->First(1).Write();           // Log
    masks.Own()->Write();             // ns Log
    masks.Kind().Write();             // ?
    (masks | *mask).Own();            // Mask
    (masks | *mask | masks).Own();    // Mask
    (masks & *mask)->Write();         // Log
    (masks + *mask).Write();          // Mask/operator+().
    (masks - *mask).Write();          // Mask/operator-().
    (masks == *mask).Write();         // ?
    (Copy() | batch).Put(1);          // /Copy()./operator|().
  }

 private:
  Batch block_;
  std::shared_ptr<DB> db_;
  int count_, *pointer_;
#ifdef EXTRA
  Log extra_, *other_;
#endif
  std::string name_;
  typedef SkipList<const char*, Less> Table;
  using Lines = std::vector<Log>;
  Table table_;
  Lines lines_;
  Batch Copy() const;
  virtual Batch* Last() { return nullptr; }
  Batch& At(int i);
  const Batch& At(int i) const;
  void (*done_)(int);
  Log* logs_[4];
  Batch guarded_ GUARDED_BY(mutex_);
  Rep* const shared_ GUARDED_BY(mutex_), *plain_;
  Log Locked(int a) LOCKS_REQUIRED(mutex_);
};

TEST_F(Writer, Runs) {
  guarded_.Put(1);                    // Batch
  Copy().Put(1);                      // Batch
  this->Flush();                      // Writer
  logs_[0]->Write();                  // Log
  plain_[0].own.Add(1);               // Stats
  other_thing_.Put(1);                // Writer::/other_thing_.
  Drop(1).ok();                       // Writer::/Drop().
  table_.Insert(1);                   // SkipList
  lines_.back().Write();              // Log
  for (const auto& line : lines_) {
    line.Write();                     // Log
  }
}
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
	require.Equal(t, "block_.Batch,db_.std::shared_ptr,db_->DB,extra_.Log,other_->Log,name_.std::string,table_.SkipList,lines_.std::vector,lines_[].Log,Copy().Batch,Last()->Batch,At().Batch,logs_[]->Log,guarded_.Batch,shared_->Rep,plain_->Rep,Locked().Log", members)
	require.Equal(t, "Rep/block.Batch,Rep/next->Rep,Rep/Find().Batch,Rep/own.Stats", cppNodeByID(res)["w.cc"].Meta["cpp_nested_members"])
}
