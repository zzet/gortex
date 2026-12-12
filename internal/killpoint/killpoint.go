// Package killpoint is a test seam for crash-recovery tests.
//
// A crash-recovery test needs the process under test to stop at a named
// point in its work and stay there until the test kills it, so the state the
// kill leaves on disk is the state that point describes and not whatever the
// process reached a few milliseconds later. Callers mark such points with
// Reached(phase); phase names belong to the callers.
//
// The seam is armed only by the GORTEX_TEST_KILL_AT environment variable as
// the process saw it at start, through ArmFromEnv. Nothing else arms it: not
// configuration, not a tool call, not the REST API, and not an environment
// variable set after start. Unarmed, Reached is one atomic load and returns.
//
// Armed, a Reached call for the armed phase logs at Error level, syncs the
// logger and parks the calling goroutine in a sleep loop until the process
// is killed. Only that goroutine stops: other goroutines (watcher re-index,
// WAL checkpoints, deferred passes) keep running until the kill lands, so a
// Reached call belongs where its caller is the only writer of the state the
// test inspects. The package sends no signals, so it behaves the same on
// every platform; the test that armed the process does the killing (on
// Windows, exec.Cmd.Process.Kill is TerminateProcess).
package killpoint

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// EnvVar names the environment variable that arms the seam. Its value is
// the phase to park at.
const EnvVar = "GORTEX_TEST_KILL_AT"

// startValue is EnvVar as the process saw it at start. ArmFromEnv reads only
// this, so a variable set later in the process's life cannot arm the seam.
var startValue = os.Getenv(EnvVar)

// state is the armed seam. A nil pointer means unarmed.
type state struct {
	phase  string
	logger *zap.Logger
	// wait blocks the parked goroutine. In a real process it never returns
	// (sleepForever); in-package unit tests swap it for one that does.
	wait func()
}

var armed atomic.Pointer[state]

// Reached marks phase as reached. Unarmed, or armed for another phase, it
// returns at once. Armed for phase, it does not return: it logs at Error
// level, syncs the logger and parks the goroutine until the process is
// killed.
func Reached(phase string) {
	if s := armed.Load(); s != nil && s.phase == phase {
		s.park()
	}
}

// Armed returns the phase the seam is armed for, or "" when it is not
// armed. Status output reads it so an armed process is visible.
func Armed() string {
	if s := armed.Load(); s != nil {
		return s.phase
	}
	return ""
}

// ArmFromEnv arms the seam when EnvVar was set, to a non-blank phase, in the
// environment the process started with, and returns that phase ("" when it
// stays unarmed). Call it once, early in process start. Arming is logged at
// Error level on logger; a nil logger logs to stderr.
func ArmFromEnv(logger *zap.Logger) string {
	phase := strings.TrimSpace(startValue)
	if phase == "" {
		return ""
	}
	arm(phase, logger, sleepForever)
	return phase
}

// ParkedMarker is the start of the line a parked process logs, up to and
// including "pid=". A parent test waits for a log line containing it before
// it kills the process; the trailing " pid=" keeps one phase name from
// matching another it is a prefix of.
func ParkedMarker(phase string) string {
	return "killpoint: parked phase=" + phase + " pid="
}

// arm installs the armed state and logs that it did. ArmFromEnv and the
// in-package unit tests share it; the tests pass a wait that returns.
// It returns a function that restores the previous state.
func arm(phase string, logger *zap.Logger, wait func()) (restore func()) {
	if logger == nil {
		logger = stderrLogger()
	}
	logger.Error("killpoint: armed; this process will park when it reaches the phase (test seam for crash-recovery tests)",
		zap.String("phase", phase),
		zap.String("env", EnvVar))
	_ = logger.Sync()
	prev := armed.Swap(&state{phase: phase, logger: logger, wait: wait})
	return func() { armed.Store(prev) }
}

// park logs the parked line, syncs the logger so the line is on disk before
// anyone acts on it, then blocks.
func (s *state) park() {
	s.logger.Error(fmt.Sprintf("%s%d", ParkedMarker(s.phase), os.Getpid()),
		zap.String("env", EnvVar))
	_ = s.logger.Sync()
	s.wait()
}

// sleepForever blocks the calling goroutine until the process is killed. A
// sleep loop rather than an empty select: a small child process whose only
// other goroutines are blocked would otherwise be stopped by the runtime's
// "all goroutines are asleep" check before the parent kills it.
func sleepForever() {
	for {
		time.Sleep(time.Hour)
	}
}

// stderrLogger is the logger used when the caller passes none.
func stderrLogger() *zap.Logger {
	core := zapcore.NewCore(
		zapcore.NewConsoleEncoder(zap.NewProductionEncoderConfig()),
		zapcore.Lock(os.Stderr),
		zapcore.DebugLevel)
	return zap.New(core)
}
