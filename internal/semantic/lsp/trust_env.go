package lsp

import (
	"slices"
	"sync/atomic"
)

// trustEnvIgnored makes this process ignore the build trust variables. The
// variables are read from the daemon's environment; an embedded `gortex mcp`
// runs with whatever environment its MCP client hands it, so it sets this
// and reads trust only from the user config.
var trustEnvIgnored atomic.Bool

// IgnoreTrustEnvironment sets whether this process ignores the build trust
// variables (each server's trust variable, TrustAllBuildsEnv and
// AllowLocalBuildServersEnv). When ignoring them it returns the names of
// those set to a truthy value, so the caller can say which it ignores.
func IgnoreTrustEnvironment(ignore bool) []string {
	trustEnvIgnored.Store(ignore)
	if !ignore {
		return nil
	}
	var set []string
	for _, name := range TrustEnvNames() {
		if envTruthy(name) {
			set = append(set, name)
		}
	}
	return set
}

// TrustEnvironmentIgnored reports whether this process ignores the build
// trust variables (IgnoreTrustEnvironment).
func TrustEnvironmentIgnored() bool { return trustEnvIgnored.Load() }

// trustEnv reports whether the build trust variable name is set to a truthy
// value and this process reads build trust from its environment.
func trustEnv(name string) bool {
	return !trustEnvIgnored.Load() && envTruthy(name)
}

// TrustEnvNames lists every build trust variable — each registry server's
// trust variable, TrustAllBuildsEnv and AllowLocalBuildServersEnv — sorted.
func TrustEnvNames() []string {
	names := []string{TrustAllBuildsEnv, AllowLocalBuildServersEnv}
	for i := range Servers {
		if Servers[i].TrustBuildEnv != "" {
			names = append(names, Servers[i].TrustBuildEnv)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}
