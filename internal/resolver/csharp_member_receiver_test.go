package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// A read through an injected context field carries the field's type, so
// it binds to that type's property and not to a same-named property of
// another class: 0.95 when the two types share a directory, 0.85 when
// they do not. find_usages on the property then lists the reader.
func TestResolveCSharp_MemberReceiver_BindsDbSetProperty(t *testing.T) {
	const context = `namespace App.Data {
public class Order { }
public class AppDbContext : DbContext { public DbSet<Order> Orders { get; set; } }
}`
	const decoy = `namespace App.Archive {
public class OtherContext { public DbSet<Order> Orders { get; set; } }
}`
	const service = `namespace App.Services {
public class OrderService {
    private readonly AppDbContext _db;
    public Order Find(int id) => _db.Orders.Find(id);
}
}`
	for name, tc := range map[string]struct {
		servicePath, decoyPath string
		confidence             float64
	}{
		"same directory":  {"Data/OrderService.cs", "Data/OtherContext.cs", 0.95},
		"other directory": {"Services/OrderService.cs", "Services/OtherContext.cs", 0.85},
	} {
		t.Run(name, func(t *testing.T) {
			g := buildCSharpResolverGraph(t, map[string]string{
				"Data/AppDbContext.cs": context,
				tc.decoyPath:           decoy,
				tc.servicePath:         service,
			})
			New(g).ResolveAll()

			find := tc.servicePath + "::OrderService.Find"
			property := "Data/AppDbContext.cs::AppDbContext.Orders"
			decoyProperty := tc.decoyPath + "::OtherContext.Orders"

			var reads []*graph.Edge
			for _, e := range g.GetOutEdges(find) {
				if e.Kind == graph.EdgeReads && (e.To == property || e.To == decoyProperty) {
					reads = append(reads, e)
				}
			}
			require.Len(t, reads, 1, "Find reads one Orders property")
			assert.Equal(t, property, reads[0].To)
			assert.Equal(t, tc.confidence, reads[0].Confidence)
			assert.Equal(t, "AppDbContext", reads[0].Meta["receiver_type"])

			users := func(id string) []string {
				var from []string
				for _, e := range query.NewEngine(g).FindUsages(id).Edges {
					from = append(from, e.From)
				}
				return from
			}
			assert.Contains(t, users(property), find)
			assert.NotContains(t, users(decoyProperty), find)
		})
	}
}
