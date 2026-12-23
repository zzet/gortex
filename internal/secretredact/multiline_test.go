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

func TestConfigLeafDotenvResumesAfterVerifiedClose(t *testing.T) {
	const input = "REGION=fixture-before\r\n" +
		"API_TOKEN='first value\r\ninert fixture value B71\\'\r\n" +
		"APP_SECRET=\"first\"stray\r\nENV_LIKE=frame payload C32\r\nclosing fixture C33\" # neighbor comment\r\n" +
		"PORT=\"fixture-after\"\r\n"
	got, hits := redactDotenvQuotes(input, false)
	requireText := []string{"fixture-before", "fixture-after", "# neighbor comment"}
	for _, text := range requireText {
		if !strings.Contains(got, text) {
			t.Errorf("neighbor missing: %q", got)
		}
	}
	for _, text := range []string{"first value", "inert fixture value B71", "stray", "frame payload C32", "closing fixture C33"} {
		if strings.Contains(got, text) {
			t.Errorf("credential text remains: %q", got)
		}
	}
	if hits != 2 || strings.Count(got, "\r\n") != strings.Count(input, "\r\n") {
		t.Errorf("got %d hits or changed line boundaries: %q", hits, got)
	}
}

func TestConfigLeafDotenvWithholdsAmbiguousCredentialToEOF(t *testing.T) {
	const input = "REGION=fixture-before\nAPI_TOKEN=\"first value\n" +
		"ENV_LIKE=inert fixture B71\nANOTHER=\"inert fixture B72\"\n"
	got, hits := ConfigLeaf("fixture.env", input)
	if hits == 0 || !strings.Contains(got, "fixture-before") || strings.Contains(got, "inert fixture") ||
		strings.Count(got, "\n") != strings.Count(input, "\n") {
		t.Errorf("unsafe ambiguous-boundary redaction: %q", got)
	}
}

func TestConfigLeafHCLMultilineTemplatePreservesNeighbors(t *testing.T) {
	const input = `note = "${format(
  "%s",
  /* a comment within the expression */
  "${replace("/*", "x", "y")}"
)}"
api_token = <<REF
  ${var.token}
  REF
db_password = <<VALUE
${var.token} inert fixture value B71
    VALUE
region_after = "fixture-after"
`
	const want = `note = "${format(
  "%s",
  /* a comment within the expression */
  "${replace("/*", "x", "y")}"
)}"
api_token = <<REF
  ${var.token}
  REF
db_password = <<VALUE
` + Placeholder + `
    VALUE
region_after = "fixture-after"
`
	for _, newline := range []string{"\n", "\r\n"} {
		raw := strings.ReplaceAll(input, "\n", newline)
		expected := strings.ReplaceAll(want, "\n", newline)
		if got, hits := redactHCLHeredocs(raw); got != expected || hits != 1 {
			t.Errorf("got %d redactions and %q, want one and %q", hits, got, expected)
		}
	}
}

func TestConfigLeafDotenvKeepsVerifiedBenignMultilineValue(t *testing.T) {
	const input = "NOTES=\"ordinary text\nAPI_TOKEN='${FIXTURE_REF}\nbenign literal text'\nend\"\n" +
		"PORT=fixture-after\n"
	if got, hits := redactDotenvQuotes(input, false); got != input || hits != 0 {
		t.Errorf("quoted benign value changed: %q", got)
	}
}

func TestConfigLeafDotenvQuotedEscapeVariants(t *testing.T) {
	const doubleValue = "API_TOKEN=\"first\\\"literal\ninert fixture value B71\"\n"
	const backtickValue = "DB_PASSWORD=`first\\`literal\ninert fixture value B72`\n"
	const singleValue = "APP_SECRET='inert fixture value B73\\'\n"
	const input = doubleValue + backtickValue + singleValue + "PORT=fixture-after\n"
	got, hits := ConfigLeaf("fixture.env", input)
	if hits == 0 || strings.Contains(got, "inert fixture") || !strings.Contains(got, "PORT=fixture-after") ||
		strings.Count(got, "\n") != strings.Count(input, "\n") {
		t.Errorf("incorrect quoted escape handling: %q", got)
	}
}

func TestConfigLeafDotenvDoesNotSkipCompetingCredential(t *testing.T) {
	for _, tc := range []struct {
		name, input string
	}{
		{
			"same delimiter",
			"NOTES=\"unresolved outer\nAPI_TOKEN=\"credential starts\ninert fixture value B71\"\nPORT=fixture-after\n",
		},
		{
			"overlapping different delimiters",
			"NOTES=\"unresolved outer\nAPI_TOKEN='credential starts\ninert fixture value B71\npossible outer\"\nverified inner'\nPORT=fixture-after\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, hits := ConfigLeaf("fixture.env", tc.input)
			if hits == 0 || strings.Contains(got, "inert fixture value B71") ||
				!strings.Contains(got, "PORT=fixture-after") ||
				strings.Count(got, "\n") != strings.Count(tc.input, "\n") {
				t.Errorf("competing credential or neighboring text mishandled: %q", got)
			}
		})
	}
}

// Shells and dotenv parsers disagree on \' in a single-quoted value. A
// credential is withheld to the later end, without hiding what follows it.
func TestConfigLeafDotenvBackslashBeforeQuote(t *testing.T) {
	const marker = "inert fixture value B71"
	for _, tc := range []struct{ name, in, want string }{
		{"end of the opening line", "DB_PASSWORD='abc\\'\n" + marker + "'\nPORT=1\n", "DB_PASSWORD='" + Placeholder + "\n'\nPORT=1\n"},
		{"before a comment", "DB_PASSWORD='abc\\' # x\n" + marker + "'\nPORT=1\n", "DB_PASSWORD='" + Placeholder + "\n'\nPORT=1\n"},
		{"end of a later line", "DB_PASSWORD='abc\r\ndef\\'\r\n" + marker + "'\r\nPORT=1\r\n", "DB_PASSWORD='" + Placeholder + "\r\n\r\n'\r\nPORT=1\r\n"},
		{"several times", "DB_PASSWORD='abc\\'\ndef\\'\n" + marker + "'\nPORT=1\n", "DB_PASSWORD='" + Placeholder + "\n\n'\nPORT=1\n"},
		{"stray quote after it", "DB_PASSWORD='abc\\'\nit's\n" + marker + "'\nPORT=1\n", "DB_PASSWORD='" + Placeholder + "\n\n'\nPORT=1\n"},
		{"closed by an assignment-shaped line", "DB_PASSWORD='abc\\'\nNAME=\"" + marker + "'\nPORT=1\n", "DB_PASSWORD='" + Placeholder + "\n'\nPORT=1\n"},
		{"credential that outlasts the longer reading", "DB_PASSWORD='abc\\'\nAPI_TOKEN=\"foo'\n" + marker + "\"\nPORT=1\n", "DB_PASSWORD='" + Placeholder + "\n\n\"\nPORT=1\n"},
		{"benign value opened inside the longer reading", "DB_PASSWORD='abc\\'\nNAME=\"foo'\nAPI_TOKEN='x\n" + marker + "'\nend\"\nPORT=1\n", "DB_PASSWORD='" + Placeholder + "\n'\nAPI_TOKEN='" + Placeholder + "\n'\nend\"\nPORT=1\n"},
		{"double quotes", "DB_PASSWORD=\"abc\\\\\"\n" + marker + "\"\nPORT=1\n", "DB_PASSWORD=\"" + Placeholder + "\n\"\nPORT=1\n"},
		{"value that really ends there", "DB_PASSWORD='abc\\'\nNAME='app'\nPORT=1\n", "DB_PASSWORD='" + Placeholder + "'\nNAME='app'\nPORT=1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, hits := ConfigLeaf(".env", tc.in); got != tc.want || hits == 0 {
				t.Errorf("hits=%d\n got %q\nwant %q", hits, got, tc.want)
			}
		})
	}
}

// An outer value that holds its own delimiter may have ended earlier, so it
// cannot vouch for a multi-line credential after that point.
func TestConfigLeafDotenvUncleanOuterValueDoesNotHideCredential(t *testing.T) {
	const marker = "inert fixture value B71"
	for _, tc := range []struct{ name, before, after string }{
		{"opening line", "NAME=\"x\",\n", "see \"docs\"\n"},
		{"closing line", "NAME=\"x\n", "see \"docs\"\n"},
		{"earlier value never closed", "OTHER=\"\nNAME=\"\n", "docs\"\n"},
		{"backticks", "NAME=`x\n", "docs`\n"},
		{"between", "NAME=\"x\na \"b\" c\n", "docs\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.before + "DB_PASSWORD='abc\n" + marker + "'\n" + tc.after + "PORT=1\n"
			want := tc.before + "DB_PASSWORD='" + Placeholder + "\n'\n" + tc.after + "PORT=1\n"
			if got, _ := ConfigLeaf(".env", in); got != want {
				t.Errorf("\n got %q\nwant %q", got, want)
			}
		})
	}
}
