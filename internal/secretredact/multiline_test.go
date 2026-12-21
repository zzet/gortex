package secretredact

import (
	"strings"
	"testing"
)

func TestConfigLeafMultilineCredentialSyntax(t *testing.T) {
	const marker = "inert fixture value B71"
	for _, tc := range []struct {
		name, path, start, end string
	}{
		{"toml basic", "config.toml", "api_token = \"\"\"\nfirst value\n", " with \"quotes\"\n\"\"\""},
		{"toml literal", "config.toml", "api_token = '''\r\nfirst value\r\n", "\r\n'''"},
		{"hcl heredoc", "config.tf", "api_token = <<VALUE\nfirst value\n", "\nVALUE"},
		{"hcl indented", "config.hcl", "  api_token = trimspace(<<-VALUE\n    first value\n    ", "\n    VALUE\n  )"},
		{"dotenv double", ".env", "export API_TOKEN=\"first value\n", "\" # keep"},
		{"dotenv single", "app.env", "API_TOKEN='first value\n", "'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.start + marker + tc.end + "\nPORT=8080\n"
			out, hits := ConfigLeaf(tc.path, in)
			if hits == 0 || strings.Contains(out, marker) || !strings.Contains(out, "PORT=8080") {
				t.Fatalf("redaction or neighboring text lost: %q", out)
			}
			if strings.Contains(out, "first value") || strings.Count(out, "\n") != strings.Count(in, "\n") ||
				strings.Count(out, "\r\n") != strings.Count(in, "\r\n") {
				t.Fatalf("redaction did not preserve line coordinates: %q", out)
			}
			if !NeedsWholeFileRedaction(tc.path, []byte(in), true) {
				t.Fatal("partial reads must use the full config context")
			}
		})
	}
}

func TestConfigLeafKeepsBenignMultilineValues(t *testing.T) {
	for path, in := range map[string]string{
		"config.toml": "notes = '''\nordinary text\n'''\n# api_token = '''\nPORT=8080\n",
		"config.tf":   "notes = <<VALUE\nordinary text\nVALUE\n// notes = <<VALUE\nPORT=8080\n",
		".env":        "NOTES=\"ordinary\ntext\"\nPORT=8080\n",
	} {
		if out, hits := ConfigLeaf(path, in); out != in || hits != 0 {
			t.Errorf("%s: benign text changed: %q", path, out)
		}
	}
}

func TestConfigLeafHCLHeredocsIgnoreBlockComments(t *testing.T) {
	const input = `/* header
api_token = <<NEVER
*/
region = "fixture-before"
note = "/* literal comment marker"
api_token = <<VALUE
first inert value
/* literal heredoc text
VALUE
region_after = "fixture-after"
`
	const want = `/* header
api_token = <<NEVER
*/
region = "fixture-before"
note = "/* literal comment marker"
api_token = <<VALUE
` + Placeholder + `

VALUE
region_after = "fixture-after"
`
	got, hits := redactHCLHeredocs(input)
	if got != want || hits != 1 {
		t.Errorf("got %d redactions and %q, want one and %q", hits, got, want)
	}
}

func TestConfigLeafHCLHeredocTerminatorsAndReferences(t *testing.T) {
	const input = `note = "${format("%s", "${replace("/*", "x", "y")}")}"
api_token = <<REF
  ${var.token}
  REF
api_token = <<VALUE
inert fixture value B71
    VALUE
region_after = "fixture-after"
`
	const want = `note = "${format("%s", "${replace("/*", "x", "y")}")}"
api_token = <<REF
  ${var.token}
  REF
api_token = <<VALUE
` + Placeholder + `
    VALUE
region_after = "fixture-after"
`
	inputCRLF := strings.ReplaceAll(input, "\n", "\r\n")
	wantCRLF := strings.ReplaceAll(want, "\n", "\r\n")
	if got, hits := redactHCLHeredocs(inputCRLF); got != wantCRLF || hits != 1 {
		t.Errorf("got %d redactions and %q, want one and %q", hits, got, wantCRLF)
	}
	full, _ := ConfigLeaf("fixture.tf", inputCRLF)
	if !strings.Contains(full, "${var.token}") || !strings.Contains(full, "fixture-after") ||
		strings.Contains(full, "inert fixture value B71") {
		t.Errorf("unexpected config redaction: %q", full)
	}
}
