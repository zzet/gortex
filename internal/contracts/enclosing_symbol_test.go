package contracts

import (
	"testing"

	"github.com/zzet/gortex/internal/parser/languages"
)

// TestEnvVarExtractor_PythonCodeAfterAMethodIsNotAttributedToIt pins that a
// read outside every function's reported range does not land on the
// closest preceding method: a dataclass field in the next class, and a
// module-level constant, are not inside PricingConfig.cost_usd.
func TestEnvVarExtractor_PythonCodeAfterAMethodIsNotAttributedToIt(t *testing.T) {
	src := []byte(`import os
from dataclasses import dataclass, field


@dataclass
class PricingConfig:
    rate: float = 1.0

    def cost_usd(self, usage: dict) -> float:
        total = usage.get("tokens", 0)
        return total * self.rate


@dataclass
class LoggingConfig:
    log_level: str = field(default_factory=lambda: os.getenv("LOG_LEVEL", "INFO"))


TIMEOUT = os.getenv("TIMEOUT", "30")
`)
	r, err := languages.NewPythonExtractor().Extract("config.py", src)
	if err != nil {
		t.Fatal(err)
	}
	method := "config.py::PricingConfig.cost_usd"
	var sawMethod bool
	for _, n := range r.Nodes {
		sawMethod = sawMethod || n.ID == method
	}
	if !sawMethod {
		t.Fatalf("fixture drift: no %s node", method)
	}

	got := map[string]string{}
	for _, c := range (&EnvVarExtractor{}).Extract("config.py", src, r.Nodes, r.Edges) {
		got[c.ID] = c.SymbolID
	}
	for _, id := range []string{"env::LOG_LEVEL", "env::TIMEOUT"} {
		sym, ok := got[id]
		if !ok {
			t.Fatalf("no %s consumer contract: %v", id, got)
		}
		if sym == method {
			t.Errorf("%s attributed to %s, which ends before the read", id, method)
		}
	}
}

// TestEnvVarExtractor_GoReadAfterAOneLineFunctionIsNotAttributedToIt pins
// that a one-line function does not capture a package-level read below it.
func TestEnvVarExtractor_GoReadAfterAOneLineFunctionIsNotAttributedToIt(t *testing.T) {
	src := []byte(`package main

import "os"

func helper() int { return 1 }

var region = os.Getenv("REGION")
`)
	r, err := languages.NewGoExtractor().Extract("main.go", src)
	if err != nil {
		t.Fatal(err)
	}
	contracts := (&EnvVarExtractor{}).Extract("main.go", src, r.Nodes, r.Edges)
	if len(contracts) != 1 || contracts[0].ID != "env::REGION" {
		t.Fatalf("want one env::REGION consumer, got %+v", contracts)
	}
	if contracts[0].SymbolID != "" {
		t.Errorf("env::REGION attributed to %q, want \"\" (package level)", contracts[0].SymbolID)
	}
}
