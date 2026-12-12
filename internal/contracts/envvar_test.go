package contracts

import (
	"testing"
)

func TestEnvVarExtractor_GoConsumer(t *testing.T) {
	ext := &EnvVarExtractor{}
	src := []byte(`
package config

func Load() {
	dbHost := os.Getenv("DATABASE_HOST")
	secret, ok := os.LookupEnv("JWT_SECRET")
}
`)
	contracts := ext.Extract("config.go", src, nil, nil)
	if len(contracts) != 2 {
		t.Fatalf("expected 2 consumer contracts, got %d", len(contracts))
	}
	assertContract(t, contracts[0], "env::DATABASE_HOST", ContractEnv, RoleConsumer)
	assertContract(t, contracts[1], "env::JWT_SECRET", ContractEnv, RoleConsumer)
}

func TestEnvVarExtractor_DotEnvProvider(t *testing.T) {
	ext := &EnvVarExtractor{}
	src := []byte(`DATABASE_HOST=localhost
DATABASE_PORT=5432
JWT_SECRET=supersecret
`)
	contracts := ext.Extract("/app/.env", src, nil, nil)
	if len(contracts) != 3 {
		t.Fatalf("expected 3 provider contracts, got %d", len(contracts))
	}
	assertContract(t, contracts[0], "env::DATABASE_HOST", ContractEnv, RoleProvider)
	assertContract(t, contracts[1], "env::DATABASE_PORT", ContractEnv, RoleProvider)
	assertContract(t, contracts[2], "env::JWT_SECRET", ContractEnv, RoleProvider)
}

// TestEnvVarExtractor_DotEnvExportAndSuffixFiles pins the two dotenv forms
// the provider scan used to miss: `export VAR=` lines, and files named
// `*.env`, which the registry detects as dotenv.
func TestEnvVarExtractor_DotEnvExportAndSuffixFiles(t *testing.T) {
	ext := &EnvVarExtractor{}
	// The last line is not an export: `exportNOSP` is one name, and a
	// lowercase-led name is never a provider.
	src := []byte("export DATABASE_URL=postgres://localhost/app\nexport\tREDIS_URL=redis://localhost\nLOG_LEVEL=debug\nexportNOSP=1\n")
	for _, path := range []string{"svc/.env", "svc/.env.example", "deploy/prod.env"} {
		got := ext.Extract(path, src, nil, nil)
		if len(got) != 3 {
			t.Fatalf("%s: expected 3 provider contracts, got %d: %v", path, len(got), got)
		}
		assertContract(t, got[0], "env::DATABASE_URL", ContractEnv, RoleProvider)
		assertContract(t, got[1], "env::REDIS_URL", ContractEnv, RoleProvider)
		assertContract(t, got[2], "env::LOG_LEVEL", ContractEnv, RoleProvider)
		if got[0].Line != 1 || got[1].Line != 2 {
			t.Errorf("%s: export lines reported at %d and %d, want 1 and 2", path, got[0].Line, got[1].Line)
		}
	}
	// Not dotenv files: no provider scan.
	for _, path := range []string{"svc/.envrc", "svc/env.go", "svc/settings.environment"} {
		for _, c := range ext.Extract(path, src, nil, nil) {
			if c.Role == RoleProvider {
				t.Errorf("%s: unexpected provider %s", path, c.ID)
			}
		}
	}
}

func TestEnvVarExtractor_TSConsumer(t *testing.T) {
	ext := &EnvVarExtractor{}
	src := []byte(`
const port = process.env.PORT;
const secret = process.env["API_KEY"];
`)
	contracts := ext.Extract("config.ts", src, nil, nil)
	if len(contracts) != 2 {
		t.Fatalf("expected 2 consumer contracts, got %d", len(contracts))
	}
	assertContract(t, contracts[0], "env::PORT", ContractEnv, RoleConsumer)
	assertContract(t, contracts[1], "env::API_KEY", ContractEnv, RoleConsumer)
}

func TestEnvVarExtractor_CommentedOptionalInExampleFiles(t *testing.T) {
	ext := &EnvVarExtractor{}
	src := []byte(`DATABASE_URL=postgres://localhost/app
# LOG_LEVEL=INFO
#DATABASE_URL=postgres://override/ignored
# export CACHE_URL=redis://localhost
# Set FAKE_VAR=1 to enable debugging
# NOTE: OTHER_VAR=2
# exportNOSP=1
`)
	for _, path := range []string{"svc/.env.example", "svc/.env.sample", "svc/.env.template", "svc/.env.dist", "svc/example.env"} {
		got := ext.Extract(path, src, nil, nil)
		if len(got) != 3 {
			t.Fatalf("%s: expected 3 provider contracts, got %d: %+v", path, len(got), got)
		}
		assertContract(t, got[0], "env::DATABASE_URL", ContractEnv, RoleProvider)
		if opt, _ := got[0].Meta["optional"].(bool); opt {
			t.Errorf("%s: active DATABASE_URL must not be marked optional", path)
		}
		assertContract(t, got[1], "env::LOG_LEVEL", ContractEnv, RoleProvider)
		if opt, _ := got[1].Meta["optional"].(bool); !opt {
			t.Errorf("%s: commented LOG_LEVEL must be marked optional", path)
		}
		if got[1].Line != 2 {
			t.Errorf("%s: LOG_LEVEL line = %d, want 2", path, got[1].Line)
		}
		assertContract(t, got[2], "env::CACHE_URL", ContractEnv, RoleProvider)
		if opt, _ := got[2].Meta["optional"].(bool); !opt {
			t.Errorf("%s: commented export CACHE_URL must be marked optional", path)
		}
		if got[2].Line != 4 {
			t.Errorf("%s: CACHE_URL line = %d, want 4", path, got[2].Line)
		}
	}

	// Regular live dotenv files must NOT treat commented-out entries as providers.
	for _, path := range []string{"svc/.env", "deploy/prod.env", "svc/.env.local"} {
		got := ext.Extract(path, src, nil, nil)
		if len(got) != 1 {
			t.Fatalf("%s: expected only 1 active provider, got %d: %+v", path, len(got), got)
		}
		assertContract(t, got[0], "env::DATABASE_URL", ContractEnv, RoleProvider)
	}
}

func TestEnvVarExtractor_ConsumerDefaults(t *testing.T) {
	ext := &EnvVarExtractor{}

	pySrc := []byte(`import os
db = os.environ["DATABASE_URL"]
req = os.getenv("REQUIRED_TOKEN")
level = os.getenv("LOG_LEVEL", "INFO")
dsn = os.getenv('SENTRY_DSN', '')
ttl = os.environ.get("CACHE_TTL", "60")
plain = os.environ.get("PLAIN_KEY")
pair = (os.getenv("FIRST_ONLY"), os.getenv("SECOND_ONLY"))
`)
	pyGot := ext.Extract("config.py", pySrc, nil, nil)
	pyDefaults := make(map[string]bool, len(pyGot))
	for _, c := range pyGot {
		if c.Role != RoleConsumer {
			continue
		}
		v, _ := c.Meta["has_default"].(bool)
		pyDefaults[c.ID] = v
	}
	wantPy := map[string]bool{
		"env::DATABASE_URL":   false,
		"env::REQUIRED_TOKEN": false,
		"env::LOG_LEVEL":      true,
		"env::SENTRY_DSN":     true,
		"env::CACHE_TTL":      true,
		"env::PLAIN_KEY":      false,
		"env::FIRST_ONLY":     false,
		"env::SECOND_ONLY":    false,
	}
	if len(pyDefaults) != len(wantPy) {
		t.Fatalf("python consumers = %v, want %v", pyDefaults, wantPy)
	}
	for id, want := range wantPy {
		if got, ok := pyDefaults[id]; !ok || got != want {
			t.Errorf("python %s has_default=%v (present=%v), want %v", id, got, ok, want)
		}
	}

	tsSrc := []byte(`
const port = process.env.PORT;
const level = process.env.LOG_LEVEL ?? "info";
const host = process.env.HOST || "localhost";
const key = process.env["API_KEY"];
const region = process.env["REGION"] ?? "us-east-1";
const env = process.env['NODE_MODE'] || 'dev';
`)
	tsGot := ext.Extract("config.ts", tsSrc, nil, nil)
	tsDefaults := make(map[string]bool, len(tsGot))
	for _, c := range tsGot {
		if c.Role != RoleConsumer {
			continue
		}
		v, _ := c.Meta["has_default"].(bool)
		tsDefaults[c.ID] = v
	}
	wantTS := map[string]bool{
		"env::PORT":      false,
		"env::LOG_LEVEL": true,
		"env::HOST":      true,
		"env::API_KEY":   false,
		"env::REGION":    true,
		"env::NODE_MODE": true,
	}
	if len(tsDefaults) != len(wantTS) {
		t.Fatalf("ts consumers = %v, want %v", tsDefaults, wantTS)
	}
	for id, want := range wantTS {
		if got, ok := tsDefaults[id]; !ok || got != want {
			t.Errorf("ts %s has_default=%v (present=%v), want %v", id, got, ok, want)
		}
	}
}

func TestEnvVarExtractor_PythonUnsetHandledReads(t *testing.T) {
	src := []byte(`import os
topic = os.getenv("TOPIC") or "alerts"
live = os.environ.get("LIVE") == "1"
mode = os.getenv('MODE') != "off"
dry = os.environ.get("DRY_RUN") in ("1", "true")
skip = os.getenv("SKIP") not in (None, "")
if "debug" in os.environ.get("FLAGS"):
    pass
missing = os.getenv("TRACE") is None
lower = os.getenv("REGION").lower()
port = int(os.environ.get("PORT"))
limit = os.getenv("LIMIT") > "5"
plain = os.environ.get("PLAIN_KEY")
`)
	want := map[string]bool{
		"env::TOPIC": true, "env::LIVE": true, "env::MODE": true, "env::DRY_RUN": true,
		"env::SKIP": true, "env::TRACE": true, "env::FLAGS": false,
		"env::REGION": false, "env::PORT": false, "env::LIMIT": false, "env::PLAIN_KEY": false,
	}
	got := make(map[string]bool)
	for _, c := range (&EnvVarExtractor{}).Extract("config.py", src, nil, nil) {
		if c.Role == RoleConsumer {
			got[c.ID], _ = c.Meta["has_default"].(bool)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("consumers = %v, want %v", got, want)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s has_default=%v, want %v", id, got[id], w)
		}
	}
}

func TestEnvVarExtractor_OptionalEnvMatchAndValidate(t *testing.T) {
	ext := &EnvVarExtractor{}
	envExample := []byte(`DATABASE_URL=postgres://localhost/app
# LOG_LEVEL=INFO
# UNUSED_OPT=1
`)
	pyConfig := []byte(`import os
db = os.environ["DATABASE_URL"]
level = os.getenv("LOG_LEVEL", "INFO")
dsn = os.getenv("SENTRY_DSN", "")
missing = os.environ["MISSING_REQ"]
`)

	reg := NewRegistry()
	reg.AddAll(ext.Extract("svc/.env.example", envExample, nil, nil), "svc")
	reg.AddAll(ext.Extract("svc/config.py", pyConfig, nil, nil), "svc")

	// All extracted contracts remain visible in Registry listings (`contracts list`).
	if len(reg.ByID("env::SENTRY_DSN")) != 1 {
		t.Fatalf("expected env::SENTRY_DSN in registry, got %+v", reg.ByID("env::SENTRY_DSN"))
	}

	res := Match(reg)
	matchedIDs := make(map[string]bool, len(res.Matched))
	for _, m := range res.Matched {
		matchedIDs[m.ContractID] = true
	}
	if !matchedIDs["env::DATABASE_URL"] || !matchedIDs["env::LOG_LEVEL"] {
		t.Fatalf("expected DATABASE_URL and LOG_LEVEL matched, got %+v", res.Matched)
	}
	if len(res.OrphanProviders) != 0 {
		t.Errorf("optional commented provider must not become orphan provider, got %+v", res.OrphanProviders)
	}
	if len(res.OrphanConsumers) != 1 || res.OrphanConsumers[0].ID != "env::MISSING_REQ" {
		t.Fatalf("expected only env::MISSING_REQ as orphan consumer, got %+v", res.OrphanConsumers)
	}

	issues := Validate(reg, nil)
	if len(issues) != 1 || issues[0].Kind != IssueOrphanConsumer || issues[0].ContractID != "env::MISSING_REQ" {
		t.Fatalf("expected only env::MISSING_REQ orphan issue in Validate, got %+v", issues)
	}
}
