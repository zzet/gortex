package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const loadRefused = "Load failed: 5: Input/output error\nTry running `launchctl bootstrap` as root for richer errors.\n"

// fakeLaunchd models what matters here: load leaves a loaded service alone and
// exits 0, and is refused the same way while an unload is still settling.
type fakeLaunchd struct {
	loaded      map[string]string // service path -> program
	installs    string            // program the plist names
	domain      string            // domain of the caller's session, gui/501 by default
	refuseLoads int
	slowBootout int // bootouts that leave the service loaded
	unreadable  int // queries that get no answer
	answers     int // when set, queries after this many get no answer
	calls       []string
	pauses      int
}

const pausesAllowed = 10

func (f *fakeLaunchd) run(args ...string) (string, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	switch args[0] {
	case "bootout":
		if f.slowBootout > 0 {
			f.slowBootout--
			return "Boot-out failed: 36: Operation now in progress\n", fmt.Errorf("exit status 36")
		}
		delete(f.loaded, args[1])
	case "load":
		if len(f.loaded) > 0 {
			return loadRefused, nil
		}
		if f.refuseLoads > 0 {
			f.refuseLoads--
			return loadRefused, nil
		}
		domain := f.domain
		if domain == "" {
			domain = "gui/501"
		}
		f.loaded[domain+"/"+daemonServiceName] = f.installs
	}
	return "", nil
}

func (f *fakeLaunchd) probe(servicePath string) (string, int, error) {
	if f.unreadable > 0 {
		f.unreadable--
		return "", 1, nil
	}
	if f.answers > 0 {
		if f.answers--; f.answers == 0 {
			f.unreadable = 1000
		}
	}
	program, ok := f.loaded[servicePath]
	if !ok {
		return launchctlPrintNoService, launchctlNoSuchService, nil
	}
	return fmt.Sprintf("%s = {\n\tstate = running\n\tprogram = %s\n}\n", servicePath, program), 0, nil
}

func (f *fakeLaunchd) replace() error {
	r := launchdReload{uid: 501, run: f.run, probe: f.probe, pause: func() bool {
		f.pauses++
		return f.pauses < pausesAllowed
	}}
	return r.replace("/plist", "/two/gortex")
}

func TestLaunchdReloadReplacesTheLoadedProgram(t *testing.T) {
	gui, user := "gui/501/"+daemonServiceName, "user/501/"+daemonServiceName
	for name, tc := range map[string]struct {
		loaded  []string
		session string
	}{
		"gui service from a gui session":  {[]string{gui}, "gui/501"},
		"gui service from ssh":            {[]string{gui}, "user/501"},
		"user service from a gui session": {[]string{user}, "gui/501"},
		"a service in both domains":       {[]string{gui, user}, "gui/501"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeLaunchd{loaded: map[string]string{}, installs: "/two/gortex", domain: tc.session}
			for _, servicePath := range tc.loaded {
				f.loaded[servicePath] = "/one/gortex"
			}
			require.NoError(t, f.replace())
			require.Equal(t, map[string]string{tc.session + "/" + daemonServiceName: "/two/gortex"}, f.loaded)
		})
	}
}

// The same program can be loaded with older settings, so an unanswered first
// query must not pass for "nothing is loaded".
func TestLaunchdReloadReplacesTheSameProgramAfterAnUnansweredQuery(t *testing.T) {
	gui := "gui/501/" + daemonServiceName
	f := &fakeLaunchd{loaded: map[string]string{gui: "/two/gortex"}, installs: "/two/gortex", unreadable: 2}
	require.NoError(t, f.replace())
	require.Equal(t, []string{"bootout " + gui, "load -w /plist"}, f.calls)
}

func TestLaunchdReloadOnlyLoadsWhenNothingIsLoaded(t *testing.T) {
	f := &fakeLaunchd{loaded: map[string]string{}, installs: "/two/gortex"}
	require.NoError(t, f.replace())
	require.Equal(t, []string{"load -w /plist"}, f.calls)
	require.Zero(t, f.pauses)
}

func TestLaunchdReloadRetriesWhileTheOldServiceSettles(t *testing.T) {
	f := &fakeLaunchd{
		loaded:      map[string]string{"gui/501/" + daemonServiceName: "/one/gortex"},
		installs:    "/two/gortex",
		slowBootout: 2,
		refuseLoads: 2,
	}
	require.NoError(t, f.replace())
	require.Equal(t, "/two/gortex", f.loaded["gui/501/"+daemonServiceName])
	require.Equal(t, 5, f.pauses)
}

func TestLaunchdReloadReportsWhatStayedLoaded(t *testing.T) {
	gui := "gui/501/" + daemonServiceName
	cases := map[string]struct {
		launchd *fakeLaunchd
		pauses  int
		want    []string
	}{
		"old service cannot be removed": {
			&fakeLaunchd{loaded: map[string]string{gui: "/one/gortex"}, installs: "/two/gortex", slowBootout: 1000},
			pausesAllowed,
			[]string{"Operation now in progress", "launchctl bootout " + gui},
		},
		"load keeps being refused": {
			&fakeLaunchd{loaded: map[string]string{}, installs: "/two/gortex", refuseLoads: 1000},
			pausesAllowed,
			[]string{"Load failed: 5: Input/output error", "launchctl load -w /plist"},
		},
		"another program was loaded": {
			&fakeLaunchd{loaded: map[string]string{}, installs: "/three/gortex"},
			0,
			[]string{"/three/gortex instead of /two/gortex", "launchctl bootout " + gui},
		},
		"launchd cannot be queried": {
			&fakeLaunchd{loaded: map[string]string{}, installs: "/two/gortex", unreadable: 1000},
			launchdUnreadableLimit - 1,
			[]string{"launchd did not say which service is loaded"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := tc.launchd.replace()
			require.Error(t, err)
			for _, want := range tc.want {
				require.ErrorContains(t, err, want)
			}
			require.Equal(t, tc.pauses, tc.launchd.pauses)
		})
	}
}
