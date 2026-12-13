package serverstack

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/semantic"
)

// TestSemanticProviderConfigCopiesEveryField checks that a configured
// provider reaches the semantic layer whole, including max_parallel (#2312),
// which daemon-mode LSP registration passes to lsp.NewProvider.
func TestSemanticProviderConfigCopiesEveryField(t *testing.T) {
	got := semanticProviderConfig(config.SemanticProviderConfig{
		Name:        "gopls",
		Command:     "/usr/local/bin/gopls",
		Args:        []string{"serve"},
		Languages:   []string{"go"},
		Priority:    7,
		Enabled:     true,
		Mode:        "callgraph",
		Daemon:      true,
		MaxParallel: 4,
		Env:         []string{"GOFLAGS=-mod=mod"},
		Connect:     &config.SemanticConnectConfig{Network: "tcp", Address: "127.0.0.1:9000", FallbackSpawn: true},
	})

	assert.Equal(t, semantic.ProviderConfig{
		Name:        "gopls",
		Command:     "/usr/local/bin/gopls",
		Args:        []string{"serve"},
		Languages:   []string{"go"},
		Priority:    7,
		Enabled:     true,
		Mode:        "callgraph",
		Daemon:      true,
		MaxParallel: 4,
		Env:         []string{"GOFLAGS=-mod=mod"},
		Connect:     &semantic.ConnectConfig{Network: "tcp", Address: "127.0.0.1:9000", FallbackSpawn: true},
	}, got)
}

func TestSemanticProviderConfigWithoutConnect(t *testing.T) {
	got := semanticProviderConfig(config.SemanticProviderConfig{Name: "pyright", Daemon: true, MaxParallel: 2})

	assert.Nil(t, got.Connect)
	assert.Equal(t, 2, got.MaxParallel)
}

// TestSemanticProviderConfigCopiesNewFields guards against a field added to
// both provider structs later but left out of semanticProviderConfig, which
// is how max_parallel was lost. It fills every field of a configured provider
// with a non-zero value and checks that the field exists on the semantic
// side and is non-zero after the copy.
func TestSemanticProviderConfigCopiesNewFields(t *testing.T) {
	var in config.SemanticProviderConfig
	fillNonZero(t, reflect.ValueOf(&in).Elem())

	out := reflect.ValueOf(semanticProviderConfig(in))
	inType := reflect.TypeFor[config.SemanticProviderConfig]()
	for i := range inType.NumField() {
		name := inType.Field(i).Name
		field := out.FieldByName(name)
		if !assert.Truef(t, field.IsValid(), "semantic.ProviderConfig has no field %s", name) {
			continue
		}
		assert.Falsef(t, field.IsZero(), "semanticProviderConfig does not copy %s", name)
	}
}

// fillNonZero sets every exported field reachable from v to a non-zero value.
func fillNonZero(t *testing.T, v reflect.Value) {
	t.Helper()

	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillNonZero(t, v.Index(0))
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillNonZero(t, v.Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillNonZero(t, v.Field(i))
			}
		}
	default:
		require.Failf(t, "unsupported field kind", "fillNonZero does not handle %s", v.Type())
	}
}
