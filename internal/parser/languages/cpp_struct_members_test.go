package languages

import (
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// cppMemberTypeSource declares one type with every form of member function.
// KEYWORD is class or struct; both have to extract to the same members.
const cppMemberTypeSource = `int scale(int n);
namespace bank {
struct Outer {
KEYWORD Account : public Base {
public:
  Account() { scale(1); }
  ~Account() { scale(2); }
  int now() const { return scale(3); }
  static int make() { return scale(4); }
  bool operator==(const Account& other) const { return scale(5); }
  Account& self() { return *this; }
  template <typename T>
  T pick(T value) {
    return scale(value);
  }
  template <typename T>
  Account(T value) { scale(value); }
  int later() const;
  Helper helper;
};
};
}
int bank::Account::later() const { return scale(6); }
`

func TestCppExtractor_ClassAndStructMembersMatch(t *testing.T) {
	type member struct {
		id, name, ns       string
		startLine, endLine int
	}
	extract := func(keyword string) (members []member, calls []string) {
		src := strings.Replace(cppMemberTypeSource, "KEYWORD", keyword, 1)
		res, err := NewCppExtractor().Extract("a.cpp", []byte(src))
		require.NoError(t, err)

		owner := cppNodeByID(res)["a.cpp::Account"]
		require.NotNil(t, owner)
		assert.Equal(t, keyword, owner.Meta["type_flavor"])
		assert.Equal(t, "bank", owner.Meta["scope_ns"])
		assert.Equal(t, "Base", owner.Meta["scope_parent"])

		memberOf := map[string]int{}
		for _, e := range res.Edges {
			switch {
			case e.Kind == graph.EdgeMemberOf && e.To == owner.ID:
				memberOf[e.From]++
			case e.Kind == graph.EdgeCalls:
				calls = append(calls, e.From+" "+e.To)
			}
		}
		for _, n := range res.Nodes {
			// A member stored as a free function would be a second node here.
			assert.NotEqual(t, graph.KindFunction, n.Kind, "%s is a member", n.ID)
			if n.Kind != graph.KindMethod {
				continue
			}
			assert.Equal(t, "Account", n.Meta["receiver"], n.ID)
			assert.Equal(t, 1, memberOf[n.ID], "%s belongs to the type once", n.ID)
			ns, _ := n.Meta["scope_ns"].(string)
			members = append(members, member{n.ID, n.Name, ns, n.StartLine, n.EndLine})
		}
		sort.Strings(calls)
		return members, calls
	}

	classMembers, classCalls := extract("class")
	structMembers, structCalls := extract("struct")

	assert.Equal(t, []member{
		{"a.cpp::Account.Account", "Account", "bank", 6, 6},
		{"a.cpp::Account.~Account", "~Account", "bank", 7, 7},
		{"a.cpp::Account.now", "now", "bank", 8, 8},
		{"a.cpp::Account.make", "make", "bank", 9, 9},
		{"a.cpp::Account.operator==", "operator==", "bank", 10, 10},
		{"a.cpp::Account.self", "self", "bank", 11, 11},
		{"a.cpp::Account.pick", "pick", "bank", 13, 15},
		{"a.cpp::Account.Account_L17", "Account", "bank", 17, 17},
		{"a.cpp::Account.later", "later", "bank", 23, 23},
	}, structMembers)
	assert.Equal(t, classMembers, structMembers)
	assert.Len(t, structCalls, 8, "every call in a member body has its member as caller")
	assert.Equal(t, classCalls, structCalls)
}

// A friend defined in the body is a free function, not a member.
func TestCppExtractor_StructFriendStaysFreeFunction(t *testing.T) {
	res, err := NewCppExtractor().Extract("f.cpp", []byte(`struct Point {
  friend int norm(const Point& p) { return p.x; }
  int x;
};
`))
	require.NoError(t, err)
	fn := cppNodeByID(res)["f.cpp::norm"]
	require.NotNil(t, fn)
	assert.Equal(t, graph.KindFunction, fn.Kind)
}
