package indexer

// The edge kinds no pass is known to restate after an eviction, each held by
// one file INTO a file an edit re-derives: a test function's tests edge into
// the function it calls, a type alias's aliases edge into its underlying
// type, a goroutine launch's spawns edge into the launched function, a JSX
// parent's renders_child edge into the child component, a NATS subscriber's
// listens_on into the topic node a publisher's file also declares, and a
// decorator's annotated edge. Each target file is then edited (a body edit
// that keeps every identity), and the composed view is compared by kind with
// a clean index through the kind comparison (kindParityCheck).
//
// covered_by is not here: it comes from an imported coverage profile, not
// from an index, so no edit re-derives it.
func kindParityRestateTree() map[string]string {
	return map[string]string{
		"go.mod": "module example.com/restate\n\ngo 1.24\n",
		"prod/target.go": "package prod\n\n// Base is aliased from another file.\ntype Base struct{ n int }\n\n" +
			"// Target is called by a test in another file.\nfunc Target() int {\n\treturn 1\n}\n\n" +
			"// Worker is launched by a goroutine in another file.\nfunc Worker() {\n}\n",
		"prod/target_test.go": "package prod\n\nimport \"testing\"\n\nfunc TestTarget(t *testing.T) {\n\tif Target() != 1 {\n\t\tt.Fatal(\"target\")\n\t}\n}\n",
		"prod/alias.go":       "package prod\n\n// Alias names Base.\ntype Alias = Base\n",
		"prod/spawner.go":     "package prod\n\n// Spawn launches Worker.\nfunc Spawn() {\n\tgo Worker()\n}\n",
		"web/Child.tsx":       "export function Child() {\n  return <div>child</div>;\n}\n",
		"web/Parent.tsx":      "import { Child } from './Child';\n\nexport function Parent() {\n  return <Child />;\n}\n",
		"events/pub.go":       "package events\n\nimport \"github.com/nats-io/nats.go\"\n\n// Send publishes orders.created.\nfunc Send(nc *nats.Conn) {\n\tnc.Publish(\"orders.created\", []byte(\"x\"))\n}\n",
		"events/sub.go":       "package events\n\nimport \"github.com/nats-io/nats.go\"\n\nfunc handler(m *nats.Msg) {}\n\n// Listen subscribes to orders.created.\nfunc Listen(nc *nats.Conn) {\n\tnc.Subscribe(\"orders.created\", handler)\n}\n",
		"py/deco.py":          "def traced(fn):\n    return fn\n",
		"py/use.py":           "from deco import traced\n\n\n@traced\ndef handler():\n    return 1\n",
	}
}
