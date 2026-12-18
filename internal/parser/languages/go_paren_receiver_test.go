package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// TestGoExtractor_ParenthesizedReceiverType: Go accepts parentheses around a
// receiver type, so these methods need the IDs and receivers they would have
// without them.
func TestGoExtractor_ParenthesizedReceiverType(t *testing.T) {
	src := []byte(`package p

type T struct{}

type Box[K any] struct{}

func (t *(T)) M() {}
func (t (T)) N() {}
func (t (*T)) O() {}
func (t * (T)) P() {}
func ((T)) Q() {}
func (b *(Box[K])) R() {}
func (t ( T ) ) S() {}
func ( t * ( T ) ) U() {}
func (t *((T))) V() {}
func (_ ( *T )) W() {}
func (b ( * Box[ K ] ) ) X() {}
func (t /* a (note) */ *(T)) Y() {}
`)
	result, err := NewGoExtractor().Extract("p/file.go", src)
	require.NoError(t, err)

	nodes := map[string]*graph.Node{}
	for _, n := range result.Nodes {
		nodes[n.ID] = n
	}
	for _, tc := range []struct{ id, receiver, recvName string }{
		{"p/file.go::T.M", "T", "t"},
		{"p/file.go::T.N", "T", "t"},
		{"p/file.go::T.O", "T", "t"},
		{"p/file.go::T.P", "T", "t"},
		{"p/file.go::T.Q", "T", ""},
		{"p/file.go::Box[K].R", "Box", "b"},
		{"p/file.go::T.S", "T", "t"},
		{"p/file.go::T.U", "T", "t"},
		{"p/file.go::T.V", "T", "t"},
		{"p/file.go::T.W", "T", ""},
		{"p/file.go::Box[K].X", "Box", "b"},
		{"p/file.go::T.Y", "T", "t"},
	} {
		method := nodes[tc.id]
		if !assert.NotNil(t, method, tc.id) {
			continue
		}
		assert.Equal(t, graph.KindMethod, method.Kind, tc.id)
		assert.Equal(t, tc.receiver, method.Meta["receiver"], tc.id)
		if tc.recvName == "" {
			assert.NotContains(t, method.Meta, "recv_name", tc.id)
			continue
		}
		assert.Equal(t, tc.recvName, method.Meta["recv_name"], tc.id)
		if param := nodes[tc.id+"#param:"+tc.recvName]; assert.NotNil(t, param, tc.id) {
			assert.Equal(t, tc.receiver, param.Meta["type"], tc.id)
		}
	}

	memberOf := map[string]string{}
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeMemberOf {
			memberOf[e.From] = e.To
		}
	}
	assert.Equal(t, "p/file.go::T", memberOf["p/file.go::T.M"])
}

func TestGoORM_TableNameOverrideParenthesizedReceiver(t *testing.T) {
	res := extractGoORM(t, `package model

type Customer struct {
	ID   uint   `+"`gorm:\"primaryKey\"`"+`
	Name string
}

func (c ( *(Customer) ) ) TableName() string { return "buyers" }
`)
	models := res.edgesByKind[graph.EdgeModelsTable]
	require.Len(t, models, 1)
	assert.Equal(t, "db::orm::buyers", models[0].To)
}
