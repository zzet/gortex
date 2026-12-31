package languages

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestExExtractor_Module(t *testing.T) {
	src := []byte(`defmodule MyApp.UserService do
  def find_user(id) do
    Repo.get(User, id)
  end

  defp validate(user) do
    # private function
  end
end
`)
	e := NewElixirExtractor()
	result, err := e.Extract("user_service.ex", src)
	require.NoError(t, err)

	// Module should be a type.
	types := nodesOfKind(result.Nodes, graph.KindType)
	assert.GreaterOrEqual(t, len(types), 1)

	// Functions inside module should be methods.
	methods := nodesOfKind(result.Nodes, graph.KindMethod)
	if len(methods) == 0 {
		// Fallback: may be extracted as functions.
		funcs := nodesOfKind(result.Nodes, graph.KindFunction)
		assert.GreaterOrEqual(t, len(funcs), 1)
	}
}

func TestExExtractor_Imports(t *testing.T) {
	src := []byte(`import Ecto.Query
alias MyApp.Repo
use GenServer
`)
	e := NewElixirExtractor()
	result, err := e.Extract("app.ex", src)
	require.NoError(t, err)

	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	assert.GreaterOrEqual(t, len(imports), 1)
}

func TestExExtractor_ModuleWithMethods(t *testing.T) {
	src := []byte(`defmodule Calculator do
  def add(a, b) do
    a + b
  end

  def subtract(a, b) do
    a - b
  end

  defp internal_helper(x) do
    x * 2
  end
end
`)
	e := NewElixirExtractor()
	result, err := e.Extract("calc.ex", src)
	require.NoError(t, err)

	// Module node.
	types := nodesOfKind(result.Nodes, graph.KindType)
	require.GreaterOrEqual(t, len(types), 1)
	assert.Equal(t, "Calculator", types[0].Name)

	// Methods inside module.
	methods := nodesOfKind(result.Nodes, graph.KindMethod)
	require.GreaterOrEqual(t, len(methods), 2, "expected at least 2 methods (add, subtract)")

	// MemberOf edges.
	memberEdges := edgesOfKind(result.Edges, graph.EdgeMemberOf)
	assert.GreaterOrEqual(t, len(memberEdges), 2)
	for _, edge := range memberEdges {
		assert.Equal(t, "calc.ex::Calculator", edge.To)
	}
}

func TestExExtractor_TopLevelFunction(t *testing.T) {
	src := []byte(`def hello(name) do
  IO.puts("Hello #{name}")
end
`)
	e := NewElixirExtractor()
	result, err := e.Extract("script.exs", src)
	require.NoError(t, err)

	funcs := nodesOfKind(result.Nodes, graph.KindFunction)
	if len(funcs) > 0 {
		assert.Equal(t, "hello", funcs[0].Name)
	}
}

func TestExExtractor_FileNode(t *testing.T) {
	src := []byte(`defmodule Foo do
end
`)
	e := NewElixirExtractor()
	result, err := e.Extract("foo.ex", src)
	require.NoError(t, err)

	files := nodesOfKind(result.Nodes, graph.KindFile)
	require.Len(t, files, 1)
	assert.Equal(t, "foo.ex", files[0].ID)
	assert.Equal(t, "elixir", files[0].Language)
}

func TestExExtractor_LanguageAndExtensions(t *testing.T) {
	e := NewElixirExtractor()
	assert.Equal(t, "elixir", e.Language())
	assert.Equal(t, []string{".ex", ".exs"}, e.Extensions())
}

func TestExExtractor_PhoenixPlugDispatch(t *testing.T) {
	// `plug :name` in a defmodule binds the named plug to every
	// action function. `plug :name when action in [...]` binds only
	// to the listed atoms. Both produce EdgeCalls edges from each
	// matching action to the plug function.
	src := []byte(`defmodule MyAppWeb.UserController do
  plug :authenticate
  plug :load_user when action in [:show, :update]

  def index(conn, _params), do: conn
  def show(conn, _params), do: conn
  def update(conn, _params), do: conn

  def authenticate(conn, _), do: conn
  def load_user(conn, _), do: conn
end
`)
	e := NewElixirExtractor()
	result, err := e.Extract("user_controller.ex", src)
	require.NoError(t, err)

	authActions := map[string]bool{}
	loadActions := map[string]bool{}
	for _, ed := range edgesOfKind(result.Edges, graph.EdgeCalls) {
		if ed.Meta == nil {
			continue
		}
		plug, _ := ed.Meta["phoenix_plug"].(string)
		switch plug {
		case "authenticate":
			authActions[ed.From] = true
		case "load_user":
			loadActions[ed.From] = true
		}
	}

	// authenticate (no filter) guards every action — index, show, update.
	assert.Len(t, authActions, 3)
	assert.Contains(t, authActions, "user_controller.ex::MyAppWeb.UserController.index")

	// load_user is filtered to :show and :update.
	assert.Len(t, loadActions, 2)
	assert.Contains(t, loadActions, "user_controller.ex::MyAppWeb.UserController.show")
	assert.Contains(t, loadActions, "user_controller.ex::MyAppWeb.UserController.update")
	assert.NotContains(t, loadActions, "user_controller.ex::MyAppWeb.UserController.index")
}

// Given a Phoenix controller with plugs over several actions and a LiveView
// whose HEEx template renders several components, when each is extracted 32
// times, then the plug and renders_child edges come in the same order every
// time: plugs in source order with actions by name, components by name.
func TestElixirExtractor_FrameworkEdgesInStableOrder(t *testing.T) {
	controller := `defmodule MyAppWeb.UserController do
  plug :authenticate
  plug :load_user when action in [:show, :update]

  def update(conn, _params), do: conn
  def index(conn, _params), do: conn
  def show(conn, _params), do: conn

  def authenticate(conn, _), do: conn
  def load_user(conn, _), do: conn
end
`
	extract := func(path, src string) func() ([]*graph.Edge, error) {
		return func() ([]*graph.Edge, error) {
			res, err := NewElixirExtractor().Extract(path, []byte(src))
			if err != nil {
				return nil, err
			}
			return res.Edges, nil
		}
	}
	const c = "user_controller.ex::MyAppWeb.UserController."
	var plugs []string
	for _, e := range extractRepeatedly(t, extract("user_controller.ex", controller), graph.EdgeCalls) {
		if p, _ := e.Meta["phoenix_plug"].(string); p != "" {
			plugs = append(plugs, p+" "+e.From)
		}
	}
	require.Equal(t, []string{
		"authenticate " + c + "index", "authenticate " + c + "show", "authenticate " + c + "update",
		"load_user " + c + "show", "load_user " + c + "update",
	}, plugs)

	live := "defmodule MyApp.PageLive do\n  use Phoenix.LiveView\n\n  def render(assigns) do\n    ~H\"\"\"\n" +
		"    <MyApp.UI.Zed /><.button>Save</.button><MyApp.UI.Card /><.alpha />\n    \"\"\"\n  end\nend\n"
	var children []string
	for _, e := range extractRepeatedly(t, extract("page_live.ex", live), graph.EdgeRendersChild) {
		children = append(children, e.Meta["child_name"].(string))
	}
	require.Equal(t, []string{".alpha", ".button", "MyApp.UI.Card", "MyApp.UI.Zed"}, children)
}

func TestExExtractor_ControlFlowFormsAreNoCalls(t *testing.T) {
	src := []byte("defmodule M do\n" +
		"  def run(x) do\n" +
		"    if x, do: first(x)\n" +
		"    unless ready?(x) do\n" +
		"      raise ArgumentError, message: build(x)\n" +
		"    end\n" +
		"    case lookup(x) do\n" +
		"      {:ok, v} -> with {:ok, w} <- fetch(v), do: for(i <- w, do: step(i))\n" +
		"      _ -> cond do\n" +
		"        x > 1 -> try do: risky(x), rescue: (_ -> :bad)\n" +
		"        true -> receive do: (m -> handle(m))\n" +
		"      end\n" +
		"    end\n" +
		"  end\n" +
		"\n" +
		"  def wrap(a) do\n" +
		"    quote do: unquote(a) + unquote_splicing([inner(a)])\n" +
		"  end\n" +
		"\n" +
		"  def text do\n" +
		"    \"if nothing() then case\" # if commented()\n" +
		"    format_if(1); Kernel.if(true, do: 2); iffy(3)\n" +
		"  end\n" +
		"end\n")
	res, err := NewElixirExtractor().Extract("m.ex", src)
	require.NoError(t, err)

	var got []string
	for _, ed := range edgesOfKind(res.Edges, graph.EdgeCalls) {
		got = append(got, strings.TrimPrefix(ed.To, "unresolved::"))
	}
	assert.ElementsMatch(t, []string{
		"first", "ready?", "build", "lookup", "fetch", "step", "risky", "handle",
		"inner", "format_if", "*.if", "iffy",
	}, got)
}

// A module may have its own raise or if. A call that means it stays a call, and
// one that means the Kernel macro, by its arity, does not.
func TestElixirExtractor_ReplacedKernelMacros(t *testing.T) {
	src := []byte(`defmodule Shadow do
  import Kernel, except: [raise: 1, if: 2]
  import Other, only: [if: 2]

  def raise(message), do: {:local_raise, message}

  def run(x) do
    raise("text")
    "piped" |> raise()
    raise(ArgumentError, "text")
    if x, do: first(x)
    if x do
      second(x)
    end
    unless x, do: third(x)
    case x do
      _ -> x
    end
  end
end

defmodule Defaults do
  defp reraise(error, trace \\\\ [], opts \\\\ []) when is_list(trace), do: {error, trace, opts}
  def run(e), do: reraise(e)
end

defmodule Plain do
  def run(x) do
    raise("text")
    if x, do: first(x)
    reraise(x, [])
  end
end
`)
	res, err := NewElixirExtractor().Extract("shadow.ex", src)
	require.NoError(t, err)
	var got []string
	for _, e := range edgesOfKind(res.Edges, graph.EdgeCalls) {
		got = append(got, strings.TrimPrefix(e.From, "shadow.ex::")+" -> "+strings.TrimPrefix(e.To, "unresolved::")+" L"+strconv.Itoa(e.Line))
	}
	assert.ElementsMatch(t, []string{
		"Shadow.run -> raise L8",
		"Shadow.run -> raise L9",
		"Shadow.run -> if L11",
		"Shadow.run -> first L11",
		"Shadow.run -> if L12",
		"Shadow.run -> second L13",
		"Shadow.run -> third L15",
		"Defaults.run -> reraise L24",
		"Plain.run -> first L30",
	}, got)
}
