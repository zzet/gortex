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
