package contracts

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// providerLines lists the provider contracts as "<id>@<line>", in order.
func providerLines(cs []Contract) []string {
	var out []string
	for _, c := range cs {
		if c.Role == RoleProvider {
			out = append(out, fmt.Sprintf("%s@%d", c.ID, c.Line))
		}
	}
	return out
}

// Arguments, directives, defaults and descriptions are not query fields.
func TestGraphQLExtractor_SchemaFieldForms(t *testing.T) {
	src := `extend type Query {
  users(
    first: Int = 10
    filter: Filter = {name: "a}b", tags: ["x"]}
  ): [User!]!
  # old: String
  """
  me: described
  """
  me: User @auth(role: ADMIN) "text: x" version: String
  node (id: ID!): Node
}
type User {
  id: ID
}
type Mutation { save(input: In): User, drop: Boolean }
`
	got := (&GraphQLExtractor{}).Extract("schema.graphql", []byte(src), nil, nil)
	assert.Equal(t, []string{
		"graphql::Query::users@2",
		"graphql::Query::me@10",
		"graphql::Query::version@10",
		"graphql::Query::node@11",
		"graphql::Mutation::save@16",
		"graphql::Mutation::drop@16",
	}, providerLines(got))
}

// Only environment entries are providers, not build args, labels or anything
// else that comes after them in the file.
func TestEnvVarExtractor_ComposeEnvironmentOnly(t *testing.T) {
	src := `x-env: &env
  SHARED: "1"
services:
  api:
    image: api
    environment:
      - API_KEY=value
      - PASSED_THROUGH
      - lower=no
    command: serve
  web:
    build:
      args:
        - BUILD_ARG=1
        - OTHER_ARG=2
    environment:
      <<: *env
      WEB_PORT: 80
      WEB_HOST:
    labels:
      LABEL_NAME: x
  job:
    environment: *env
secrets:
  token:
    environment: "TOKEN"
`
	got := (&EnvVarExtractor{}).Extract("docker-compose.yml", []byte(src), nil, nil)
	assert.Equal(t, []string{
		"env::API_KEY@7",
		"env::SHARED@2",
		"env::WEB_PORT@18",
		"env::WEB_HOST@19",
	}, providerLines(got))

	// A merge that contains itself must end.
	loop := "services:\n  a:\n    environment: &e\n      <<: *e\n      A_VAR: 1\n"
	assert.NotPanics(t, func() {
		(&EnvVarExtractor{}).Extract("docker-compose.yml", []byte(loop), nil, nil)
	})
}

// Next.js serves src/pages like pages; Astro keeps its own files there.
func TestNextSrcPagesRouteExtraction(t *testing.T) {
	const page = "export default function P(){ return null }"
	assertRoutes(t, "src/pages/users/[id].tsx", page, "GET /users/{p1}")
	assertRoutes(t, "web/src/pages/index.jsx", page, "GET /")
	assertRoutes(t, "src/pages/about.js", page, "GET /about")
	assertRoutes(t, "src/pages/api/users.ts", "export default function handler(req, res) {}", "GET /api/users")

	framework := func(file, src string) []any {
		var out []any
		for _, c := range (&HTTPExtractor{}).Extract(file, []byte(src), nil, nil) {
			out = append(out, c.Meta["framework"])
		}
		return out
	}
	assert.Equal(t, []any{"nextjs"}, framework("src/pages/about.js", page))
	assert.Equal(t, []any{"astro"}, framework("src/pages/data.ts", "export const GET = () => {}"))
	assert.Empty(t, framework("src/pages/_app.tsx", page))
}

// A parameter filled from the path, query or context is not the request body.
func TestJAXRSDetect_BoundParamsAreNotTheBody(t *testing.T) {
	for _, tt := range []struct{ params, want string }{
		{`@PathParam("id") UUID id`, ""},
		{`@PathParam("id") UUID id, UserReq body`, "UserReq"},
		{`@DefaultValue("1") @QueryParam("p") Page page, @Valid UserReq body`, "UserReq"},
		{`@Context Tenant tenant, @jakarta.ws.rs.HeaderParam("X") Token t`, ""},
		{`@RestPath UUID id, final UserReq body`, "UserReq"},
		{`@PathParams UserReq body`, "UserReq"},
	} {
		body := "@GET\n@Path(\"/{id}\")\npublic User get(" + tt.params + ") {\n}"
		assert.Equal(t, tt.want, javaJAXRSDetect(body, nil).RequestType, tt.params)
	}
}

func TestCleanTSTypeExpr(t *testing.T) {
	for in, want := range map[string]string{
		"User":                       "User",
		"User | null":                "User",
		"User | null | undefined":    "User",
		"User|undefined|null":        "User",
		"User | Admin | null":        "User | Admin",
		"Map<string, User | null>":   "Map<string, User | null>",
		"User |\n null | undefined ": "User",
	} {
		assert.Equal(t, want, cleanTSTypeExpr(in), in)
	}
}

func TestLooksLikeType(t *testing.T) {
	for in, want := range map[string]bool{
		"{}": false, "&{}": false, " {} ": false, "pkg.{}": false, "": false,
		"User{}": true, "&pkg.User{}": true, "user": false,
	} {
		assert.Equal(t, want, looksLikeType(in), in)
	}
}
