package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/zzet/gortex/internal/platform"
)

const (
	// initStoreDirPattern names the temporary directory each init indexes
	// into (os.MkdirTemp pattern).
	initStoreDirPattern = "gortex-init-store-*"
	// initStoreOwnerFile records the pid of the init that owns the store.
	initStoreOwnerFile = "owner.pid"
	// initStoreOrphanAge is how long a store directory without an owner
	// file must have gone unwritten before a sweep removes it. Releases
	// before the owner file wrote none; a live index of theirs keeps writing
	// its WAL, so an hour of silence means nobody is using it.
	initStoreOrphanAge = time.Hour
)

// initInterruptContext derives a context that the first shutdown signal
// (SIGINT/SIGTERM; os.Interrupt on Windows) cancels. After that first signal
// the handler is removed, so a second one takes the default action and ends
// the process at once — the escape hatch when cleanup itself hangs. stop
// releases the handler; it is safe to call more than once.
func initInterruptContext(parent context.Context, w io.Writer) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, platform.ShutdownSignals()...)
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-sigCh:
			signal.Stop(sigCh)
			fmt.Fprintf(w, "\n[gortex init] %v received — stopping and removing the temporary index (send it again to exit immediately)\n", sig)
			cancel()
		case <-done:
		}
	}()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			signal.Stop(sigCh)
			close(done)
			cancel()
		})
	}
}

// writeInitStoreOwner stamps dir with this process's pid so a later sweep can
// tell a live init's store from one a killed init left behind.
func writeInitStoreOwner(dir string) error {
	return os.WriteFile(filepath.Join(dir, initStoreOwnerFile), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
}

// sweepStaleInitStores removes init store directories under tmp whose owner is
// gone: the recorded pid is not a live process, or — for a directory without
// an owner file — nothing in it has been written for initStoreOrphanAge.
// A kill -9, a crash or a pre-fix interrupted init leaves one of these behind,
// and on a large repository each is several gigabytes. Best effort: anything
// it cannot read or remove is left alone. Symlinks are never followed.
func sweepStaleInitStores(tmp string, logger *zap.Logger) {
	matches, err := filepath.Glob(filepath.Join(tmp, initStoreDirPattern))
	if err != nil {
		return
	}
	for _, dir := range matches {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		if reason := staleInitStoreReason(dir, time.Now()); reason != "" {
			if err := os.RemoveAll(dir); err == nil && logger != nil {
				logger.Info("gortex init: removed a stale temporary index", zap.String("dir", dir), zap.String("reason", reason))
			}
		}
	}
}

// staleInitStoreReason reports why dir is a stale init store, or "" when it
// may still belong to a running init.
func staleInitStoreReason(dir string, now time.Time) string {
	raw, err := os.ReadFile(filepath.Join(dir, initStoreOwnerFile))
	switch {
	case err == nil:
		// A half-written owner file reads empty: fall through to the age
		// check rather than reclaiming a store that is being created.
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); convErr == nil && pid > 0 {
			if pid == os.Getpid() || platform.ProcessAlive(pid) {
				return ""
			}
			return "owner process " + strconv.Itoa(pid) + " is gone"
		}
	case !os.IsNotExist(err):
		return ""
	}
	newest, ok := newestModTime(dir)
	if !ok || now.Sub(newest) < initStoreOrphanAge {
		return ""
	}
	return "no owner file and unwritten for " + now.Sub(newest).Round(time.Minute).String()
}

// newestModTime is the latest modification time of dir and its direct
// entries (the store, its WAL and shared-memory files).
func newestModTime(dir string) (time.Time, bool) {
	info, err := os.Lstat(dir)
	if err != nil {
		return time.Time{}, false
	}
	newest := info.ModTime()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, false
	}
	for _, entry := range entries {
		if fi, err := entry.Info(); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
	}
	return newest, true
}

// initResolverPerPageMessages are the resolver lines logged once per pending
// page — two per 16k edges, several hundred on a large repository. Init's
// output keeps the pass-level lines (start, periodic progress, tail phases,
// completion) and drops these unless debug logging is on.
var initResolverPerPageMessages = map[string]bool{
	"resolver: prepare page indexes": true,
	"resolver: warm lookup cache":    true,
}

// initResolverLogger is logger without the resolver's per-page lines.
func initResolverLogger(logger *zap.Logger) *zap.Logger {
	if logger == nil {
		return nil
	}
	return logger.WithOptions(zap.WrapCore(func(core zapcore.Core) zapcore.Core {
		return dropMessagesCore{Core: core, drop: initResolverPerPageMessages}
	}))
}

// dropMessagesCore discards entries whose message is in drop, below debug.
type dropMessagesCore struct {
	zapcore.Core
	drop map[string]bool
}

func (c dropMessagesCore) With(fields []zapcore.Field) zapcore.Core {
	return dropMessagesCore{Core: c.Core.With(fields), drop: c.drop}
}

func (c dropMessagesCore) Check(entry zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.drop[entry.Message] && !c.Core.Enabled(zapcore.DebugLevel) {
		return checked
	}
	return c.Core.Check(entry, checked)
}
