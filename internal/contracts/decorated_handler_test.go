package contracts

import (
	"testing"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// TestHTTPExtractor_RouteOnDecoratorLineAttributesToHandler pins that a route
// declared by a decorator or attribute above a function whose range starts at
// its def/fn line (Python, TypeScript, Rust) is attributed to that function,
// including a decorator split over lines and stacked decorators.
func TestHTTPExtractor_RouteOnDecoratorLineAttributesToHandler(t *testing.T) {
	cases := []struct {
		lang, path, src string
		ex              interface {
			Extract(string, []byte) (*parser.ExtractionResult, error)
		}
		want map[string]string
	}{
		{
			lang: "python", path: "app.py", ex: languages.NewPythonExtractor(),
			src:  "from fastapi import FastAPI\napp = FastAPI()\n\ndef helper():\n    return 1\n\n@app.get(\"/items\")\nasync def list_items():\n    return helper()\n\n@app.post(\n    \"/items\",\n)\n@auth\ndef create_item():\n    return 2\n",
			want: map[string]string{"http::GET::/items": "app.py::list_items", "http::POST::/items": "app.py::create_item"},
		},
		{
			lang: "typescript", path: "users.controller.ts", ex: languages.NewTypeScriptExtractor(),
			src:  "import { Controller, Get } from '@nestjs/common';\n\n@Controller('users')\nexport class UsersController {\n  helper() { return 1; }\n\n  @Get(':id')\n  findOne() { return this.helper(); }\n}\n",
			want: map[string]string{"http::GET::/{p1}": "users.controller.ts::UsersController.findOne"},
		},
		{
			lang: "rust", path: "main.rs", ex: languages.NewRustExtractor(),
			src:  "use actix_web::{get, post, HttpResponse};\n\nfn helper() -> i32 { 1 }\n\n#[get(\"/items\")]\nasync fn list_items() -> HttpResponse {\n    HttpResponse::Ok().finish()\n}\n\n#[post(\"/items\")]\n#[allow(unused)]\nasync fn create_item() -> HttpResponse {\n    HttpResponse::Ok().finish()\n}\n",
			want: map[string]string{"http::GET::/items": "main.rs::list_items", "http::POST::/items": "main.rs::create_item"},
		},
	}
	for _, c := range cases {
		t.Run(c.lang, func(t *testing.T) {
			r, err := c.ex.Extract(c.path, []byte(c.src))
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, k := range (&HTTPExtractor{}).Extract(c.path, []byte(c.src), r.Nodes, r.Edges) {
				if k.Role == RoleProvider {
					got[k.ID] = k.SymbolID
				}
			}
			for id, sym := range c.want {
				g, ok := got[id]
				if !ok {
					t.Fatalf("no provider %s: %v", id, got)
				}
				if g != sym {
					t.Errorf("%s attributed to %q, want %q", id, g, sym)
				}
			}
		})
	}
}
