package forge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/go-github/v88/github"

	"github.com/zzet/gortex/internal/platform"
)

type authCacheKey struct{}

type authCache struct {
	started atomic.Bool
	ready   chan struct{}
	client  *github.Client
	err     error
}

// WithAuthCache scopes one lazy authentication lookup to a command or tool
// call. Share the configured SDK client, not a token string: the credential
// and its destination stay together across preflight and concurrent PRs.
func WithAuthCache(ctx context.Context) context.Context {
	if ctx.Value(authCacheKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, authCacheKey{}, &authCache{ready: make(chan struct{})})
}

func authenticatedClient(ctx context.Context) (*github.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cache, _ := ctx.Value(authCacheKey{}).(*authCache)
	if cache == nil {
		return resolveClient(ctx)
	}
	if cache.started.CompareAndSwap(false, true) {
		cache.client, cache.err = resolveClient(ctx)
		close(cache.ready)
	} else {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-cache.ready:
		}
	}
	return cache.client, cache.err
}

func resolveClient(ctx context.Context) (*github.Client, error) {
	tok := resolveToken()
	if tok == "" && os.Getenv("GORTEX_USE_GH_AUTH") != "1" {
		return nil, ErrNotAuthenticated
	}
	base, host := enterpriseBase()
	if tok == "" {
		if host == "" {
			return nil, ErrNotAuthenticated
		}
		tok = ghAuthToken(ctx, host)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if tok == "" {
			return nil, ErrNotAuthenticated
		}
	}
	gh, err := makeGitHubClient(tok, base)
	if err != nil {
		return nil, fmt.Errorf("forge: building github client: %w", err)
	}
	return gh, nil
}

var hostLabel = regexp.MustCompile("^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$")

func ghAuthHost(u *url.URL) string {
	if isPublicGitHub(u.Host) {
		return "github.com"
	}
	name := strings.ToLower(u.Hostname())
	if name == "" || len(name) > 253 || strings.ContainsAny(u.Host, "[]") || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	for label := range strings.SplitSeq(name, ".") {
		if !hostLabel.MatchString(label) {
			return ""
		}
	}
	// gh normalizes subdomains when looking up stored credentials. Never
	// let an arbitrary endpoint select the parent site's login.
	if isPublicGitHub(name) || strings.HasSuffix(name, ".github.com") || strings.HasSuffix(name, ".github.localhost") ||
		strings.HasSuffix(name, ".ghe.com") && strings.Count(name, ".") > 2 {
		return ""
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return ""
		}
	}
	return strings.ToLower(u.Host)
}

// Only invoke a PATH-installed executable. Check both the PATH spelling
// and the resolved target, including linked worktrees (.git files).
func ghExecutable() string {
	name := "gh"
	if runtime.GOOS == "windows" {
		name = "gh.exe"
	}
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) || inCheckout(path) {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path && inCheckout(resolved) {
		return ""
	}
	if runtime.GOOS == "windows" && !strings.EqualFold(filepath.Ext(resolved), ".exe") {
		return ""
	}
	return resolved
}

func inCheckout(path string) bool {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
			return true
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}

// Bound output as well as runtime. No command output or process error is
// ever included in a diagnostic, even if gh prints a token before failing.
type tokenOutput []byte

func (out *tokenOutput) Write(p []byte) (int, error) {
	if len(p) > cap(*out)-len(*out) {
		return 0, io.ErrShortWrite
	}
	*out = append(*out, p...)
	return len(p), nil
}

var bearerToken = regexp.MustCompile("^[a-zA-Z0-9._~+/-]+=*$")

func ghAuthToken(ctx context.Context, host string) string {
	path := ghExecutable()
	if path == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "auth", "token", "--hostname", host)
	platform.ConfigureBackgroundCommand(cmd)
	cmd.Dir = filepath.Dir(path)
	// Keep the operator's gh config and keyring, not Git's repository
	// environment, shell hooks, debug flags or other token overrides.
	cmd.Env = []string{"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "GH_NO_EXTENSION_UPDATE_NOTIFIER=1", "GH_TELEMETRY=none"}
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SYSTEMROOT", "GH_CONFIG_DIR", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
		if value := os.Getenv(key); value != "" {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	out := make(tokenOutput, 0, 4096)
	cmd.Stdout = &out
	cmd.WaitDelay = 250 * time.Millisecond
	tree := platform.NewProcessTree(cmd)
	if err := tree.Start(); err != nil {
		return ""
	}
	defer tree.Close()
	if err := cmd.Wait(); err != nil || ctx.Err() != nil {
		return ""
	}
	token := bytes.TrimSpace(out)
	if !bearerToken.Match(token) {
		return ""
	}
	return string(token)
}
