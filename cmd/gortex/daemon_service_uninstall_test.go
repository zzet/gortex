package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// exitStatus stands in for *exec.ExitError, which a test cannot build with a
// chosen code.
type exitStatus uint32

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %#x", uint32(e)) }
func (e exitStatus) ExitCode() int { return int(e) }

const (
	taskMissing  = exitStatus(0x80070002)
	accessDenied = exitStatus(0x80070005)
)

// fakeRunner answers a command by its first argument that has a result.
func fakeRunner(results map[string]error) serviceRunner {
	return func(_ io.Writer, _ string, args ...string) error {
		for _, arg := range args {
			if err, ok := results[arg]; ok {
				return err
			}
		}
		return nil
	}
}

func TestUninstallWindowsTask(t *testing.T) {
	for name, tc := range map[string]struct {
		results map[string]error
		want    string // empty for success
	}{
		"removed":                  {map[string]error{"/Query": taskMissing}, ""},
		"removed, was not running": {map[string]error{"/End": exitStatus(1), "/Query": taskMissing}, ""},
		"not installed":            {map[string]error{"/End": taskMissing, "/Delete": taskMissing, "/Query": taskMissing}, ""},
		"delete refused":           {map[string]error{"/Delete": accessDenied}, "schtasks delete: exit status 0x80070005"},
		"schtasks missing":         {map[string]error{"/Delete": exec.ErrNotFound, "/Query": exec.ErrNotFound}, "schtasks delete"},
		"still registered":         {map[string]error{"/Query": nil}, "still registered"},
		"check refused":            {map[string]error{"/Query": accessDenied}, "schtasks query: exit status 0x80070005"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			var calls []string
			run := func(w io.Writer, name string, args ...string) error {
				calls = append(calls, name+" "+strings.Join(args, " "))
				return fakeRunner(tc.results)(w, name, args...)
			}
			requireUninstall(t, uninstallWindowsTask(&out, run), &out, tc.want)
			// Without /HRESULT, schtasks exits 1 for a missing task too.
			require.Contains(t, calls, "schtasks /Delete /TN GortexDaemon /F /HRESULT")
			if tc.want == "" {
				require.Contains(t, calls, "schtasks /Query /TN GortexDaemon /HRESULT")
			}
		})
	}
}

func TestUninstallSystemd(t *testing.T) {
	refused := errors.New("exit status 1")
	for name, tc := range map[string]struct {
		installed bool
		results   map[string]error
		state     string
		stateErr  error
		want      string
	}{
		"removed":                         {installed: true, state: "inactive"},
		"removed after a crash":           {installed: true, state: "failed"},
		"not installed":                   {results: map[string]error{"disable": refused}, state: "inactive"},
		"not installed, no user session":  {results: map[string]error{"disable": refused, "daemon-reload": refused}, stateErr: refused},
		"no systemd":                      {installed: true, results: map[string]error{"disable": exec.ErrNotFound, "daemon-reload": exec.ErrNotFound}, stateErr: errNoSystemd},
		"still running":                   {installed: true, results: map[string]error{"disable": refused}, state: "active", want: "still active"},
		"still starting":                  {installed: true, results: map[string]error{"disable": refused}, state: "activating", want: "still activating"},
		"still stopping":                  {installed: true, state: "deactivating", want: "still deactivating"},
		"still running without unit file": {results: map[string]error{"disable": refused}, state: "active", want: "still active"},
		"systemd cannot be asked":         {installed: true, results: map[string]error{"disable": refused}, stateErr: refused, want: "systemd did not say"},
		"disable refused":                 {installed: true, results: map[string]error{"disable": refused}, state: "inactive", want: "run this again as the user who installed the service"},
	} {
		t.Run(name, func(t *testing.T) {
			path := serviceFileInTempHome(t, systemdUnitPath, tc.installed)
			var out bytes.Buffer
			err := uninstallSystemd(&out, fakeRunner(tc.results), func() (string, error) { return tc.state, tc.stateErr })
			requireUninstall(t, err, &out, tc.want)
			requireServiceFile(t, path, tc.installed && tc.want != "")
			if tc.want != "" {
				out.Reset()
				err := uninstallSystemd(&out, fakeRunner(nil), func() (string, error) { return "inactive", nil })
				requireUninstall(t, err, &out, "")
				requireServiceFile(t, path, false)
			}
		})
	}
}

func TestUninstallLaunchd(t *testing.T) {
	gui := "gui/501/" + daemonServiceName
	for name, tc := range map[string]struct {
		installed bool
		launchd   *fakeLaunchd
		want      string
	}{
		"removed":                        {installed: true, launchd: &fakeLaunchd{}},
		"not installed":                  {launchd: &fakeLaunchd{}},
		"unload did nothing":             {installed: true, launchd: &fakeLaunchd{loaded: map[string]string{gui: "/one/gortex"}}},
		"loaded without plist":           {launchd: &fakeLaunchd{loaded: map[string]string{gui: "/one/gortex"}}},
		"old daemon is slow to exit":     {installed: true, launchd: &fakeLaunchd{loaded: map[string]string{gui: "/one/gortex"}, slowBootout: 2}},
		"still loaded":                   {installed: true, launchd: &fakeLaunchd{loaded: map[string]string{gui: "/one/gortex"}, slowBootout: 1000}, want: "Operation now in progress); run `launchctl bootout " + gui},
		"launchd cannot be asked":        {installed: true, launchd: &fakeLaunchd{unreadable: 1000}, want: "launchd did not say"},
		"not installed, cannot be asked": {launchd: &fakeLaunchd{unreadable: 1000}},
		"loaded, then cannot be asked":   {launchd: &fakeLaunchd{loaded: map[string]string{gui: "/one/gortex"}, answers: 2}, want: "launchd did not say"},
	} {
		t.Run(name, func(t *testing.T) {
			path := serviceFileInTempHome(t, launchdPlistPath, tc.installed)
			uninstall := func(out *bytes.Buffer, f *fakeLaunchd) error {
				return uninstallLaunchd(out, fakeRunner(nil), launchdReload{uid: 501, run: f.run, probe: f.probe, pause: func() bool {
					f.pauses++
					return f.pauses < pausesAllowed
				}})
			}
			var out bytes.Buffer
			requireUninstall(t, uninstall(&out, tc.launchd), &out, tc.want)
			requireServiceFile(t, path, tc.installed && tc.want != "")
			if tc.want == "" {
				require.Empty(t, tc.launchd.loaded)
				return
			}
			out.Reset()
			requireUninstall(t, uninstall(&out, &fakeLaunchd{}), &out, "")
			requireServiceFile(t, path, false)
		})
	}
}

func serviceFileInTempHome(t *testing.T, servicePath func() (string, error), create bool) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path, err := servicePath()
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(path, home), path)
	if create {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("unit"), 0o644))
	}
	return path
}

// requireServiceFile checks that a failed uninstall keeps the file, so that the
// command can be repeated, and that a successful one removes it.
func requireServiceFile(t *testing.T, path string, kept bool) {
	t.Helper()
	if kept {
		require.FileExists(t, path)
		return
	}
	require.NoFileExists(t, path)
}

func requireUninstall(t *testing.T, err error, out *bytes.Buffer, want string) {
	t.Helper()
	if want == "" {
		require.NoError(t, err)
		require.Contains(t, out.String(), "uninstalled")
		return
	}
	require.ErrorContains(t, err, want)
	require.NotContains(t, out.String(), "uninstalled")
}
