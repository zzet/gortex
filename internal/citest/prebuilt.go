package citest

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// A sharded package's shards all run the same test binary. Each shard's
// prebuild step compiles it, and meanwhile polls this workflow run's
// artifacts for the binary another shard shared. The first binary ready
// wins: a shard that finishes its compile shares the binary, and a shard
// that finds a shared binary first stops its own compile and adopts it. A
// shard that starts after the binary was shared never compiles.

// peerPollInterval spaces the artifact listings, which count against the
// repository's API rate limit.
const peerPollInterval = time.Minute

// maxArtifactBytes bounds a downloaded artifact and its extracted files.
const maxArtifactBytes = 4 << 30

// binaryRecipe is everything that decides a test binary's contents. A
// binary runs only where its recipe equals the one the job would build.
type binaryRecipe struct {
	Package string            `json:"package"`
	Root    string            `json:"root"`
	Commit  string            `json:"commit"`
	Flags   []string          `json:"flags"`
	Env     map[string]string `json:"env"`
}

type binaryMeta struct {
	Recipe  binaryRecipe `json:"recipe"`
	SHA256  string       `json:"sha256"`
	Builder string       `json:"builder"`
	Seconds float64      `json:"build_seconds"`
}

// recipeGoEnv are the go env settings that change a compiled test binary.
var recipeGoEnv = []string{"GOVERSION", "GOOS", "GOARCH", "GOAMD64", "GOARM64", "GOEXPERIMENT", "GOFLAGS", "CGO_ENABLED", "CC", "CXX", "CGO_CFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS"}

// recipeRunnerEnv names the hosted runner image, whose toolchains and
// libraries the binary was built against.
var recipeRunnerEnv = []string{"ImageOS", "ImageVersion"}

func testBinaryName(group, suffix string, windows bool) string {
	name := group + suffix + ".test"
	if windows {
		name += ".exe"
	}
	return name
}

// testBinaryFlags are the go test -c flags of a binary: race builds the race
// detector in, and cover adds the coverage the race jobs report.
func testBinaryFlags(race, cover bool) []string {
	flags := []string{}
	if race {
		flags = append(flags, raceFlags...)
	}
	if cover {
		flags = append(flags, coverFlags...)
	}
	return flags
}

func recipeFor(ctx context.Context, root string, env []string, pkg string, flags []string) (binaryRecipe, error) {
	planner := NewPlanner(root)
	planner.Env = baseEnv(env)
	commit, err := planner.exec(ctx, planner.Env, "git", "rev-parse", "HEAD")
	if err != nil {
		return binaryRecipe{}, err
	}
	out, err := planner.exec(ctx, planner.Env, append([]string{"go", "env", "-json"}, recipeGoEnv...)...)
	if err != nil {
		return binaryRecipe{}, err
	}
	values := map[string]string{}
	if err := json.Unmarshal([]byte(out), &values); err != nil {
		return binaryRecipe{}, err
	}
	for _, key := range recipeRunnerEnv {
		values[key] = envValue(planner.Env, key)
	}
	return binaryRecipe{Package: pkg, Root: planner.Root, Commit: commit, Flags: append([]string{}, flags...), Env: values}, nil
}

func (r binaryRecipe) mismatch(other binaryRecipe) string {
	a, _ := json.Marshal(r)
	b, _ := json.Marshal(other)
	if bytes.Equal(a, b) {
		return ""
	}
	switch {
	case r.Commit != other.Commit:
		return "commit " + other.Commit
	case strings.Join(r.Flags, " ") != strings.Join(other.Flags, " "):
		return "flags " + strings.Join(other.Flags, " ")
	}
	for key, value := range r.Env {
		if other.Env[key] != value {
			return fmt.Sprintf("%s=%q", key, other.Env[key])
		}
	}
	return "recipe " + string(b)
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// verifyBinary checks that dir holds the binary name for want, intact. It
// returns the binary's path and the recipe's metadata.
func verifyBinary(dir, name string, want binaryRecipe) (string, binaryMeta, error) {
	var meta binaryMeta
	binary := filepath.Join(dir, name)
	data, err := os.ReadFile(binary + ".json")
	if err != nil {
		return "", meta, err
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", meta, err
	}
	if reason := want.mismatch(meta.Recipe); reason != "" {
		return "", meta, fmt.Errorf("built for another recipe (%s)", reason)
	}
	sum, err := fileSHA256(binary)
	if err != nil {
		return "", meta, err
	}
	if sum != meta.SHA256 {
		return "", meta, fmt.Errorf("checksum %s does not match its recipe's %s", sum, meta.SHA256)
	}
	// Artifacts do not keep file modes.
	return binary, meta, os.Chmod(binary, 0755)
}

// peerFetcher downloads the binary another shard shared into dir, and
// reports whether one was shared yet.
type peerFetcher interface {
	fetch(ctx context.Context, artifact, dir string) (bool, error)
}

// errPeerUnavailable stops the polling: listing artifacts is not permitted.
var errPeerUnavailable = errors.New("cannot list this run's artifacts")

// githubPeer reads this workflow run's artifacts through the REST API.
type githubPeer struct {
	api, repo, run, token string
	client                *http.Client
}

func githubPeerFromEnv(env []string) *githubPeer {
	p := &githubPeer{envValue(env, "GITHUB_API_URL"), envValue(env, "GITHUB_REPOSITORY"), envValue(env, "GITHUB_RUN_ID"), envValue(env, "GITHUB_TOKEN"), &http.Client{Timeout: 10 * time.Minute}}
	if p.api == "" || p.repo == "" || p.run == "" || p.token == "" {
		return nil
	}
	return p
}

func (p *githubPeer) get(ctx context.Context, link string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	// The client drops the token when the download redirects to storage.
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return p.client.Do(req)
}

func (p *githubPeer) fetch(ctx context.Context, artifact, dir string) (bool, error) {
	link := fmt.Sprintf("%s/repos/%s/actions/runs/%s/artifacts?per_page=100&name=%s", strings.TrimRight(p.api, "/"), p.repo, url.PathEscape(p.run), url.QueryEscape(artifact))
	resp, err := p.get(ctx, link)
	if err != nil {
		return false, err
	}
	var listing struct {
		Artifacts []struct {
			ID      int64  `json:"id"`
			Name    string `json:"name"`
			Expired bool   `json:"expired"`
			URL     string `json:"archive_download_url"`
		} `json:"artifacts"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&listing)
	resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound:
		return false, fmt.Errorf("%w: HTTP %d", errPeerUnavailable, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return false, fmt.Errorf("listing artifacts: HTTP %d", resp.StatusCode)
	case err != nil:
		return false, err
	}
	newest, download := int64(-1), ""
	for _, a := range listing.Artifacts {
		if a.Name == artifact && !a.Expired && a.ID > newest {
			newest, download = a.ID, a.URL
		}
	}
	if download == "" {
		return false, nil
	}
	resp, err = p.get(ctx, download)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("downloading artifact %d: HTTP %d", newest, resp.StatusCode)
	}
	archive, err := os.CreateTemp(filepath.Dir(dir), "artifact-*.zip")
	if err != nil {
		return false, err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	size, err := io.Copy(archive, io.LimitReader(resp.Body, maxArtifactBytes+1))
	if err != nil {
		return false, err
	}
	if size > maxArtifactBytes {
		return false, fmt.Errorf("artifact %d exceeds %d bytes", newest, maxArtifactBytes)
	}
	if err := extractFlat(archive, size, dir); err != nil {
		return false, err
	}
	return true, nil
}

// extractFlat extracts an artifact's top-level files into dir. The shared
// directory holds plain files only, so any other entry is refused.
func extractFlat(archive io.ReaderAt, size int64, dir string) error {
	reader, err := zip.NewReader(archive, size)
	if err != nil {
		return err
	}
	var total uint64
	for _, entry := range reader.File {
		name := entry.Name
		if name == "" || name != filepath.Base(name) || strings.ContainsAny(name, `/\:`) || name == "." || name == ".." || !entry.Mode().IsRegular() {
			return fmt.Errorf("artifact entry %q is not a plain top-level file", name)
		}
		total += entry.UncompressedSize64
		if total > maxArtifactBytes {
			return fmt.Errorf("artifact expands beyond %d bytes", maxArtifactBytes)
		}
		if err := extractFile(entry, filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

func extractFile(entry *zip.File, path string) error {
	in, err := entry.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, io.LimitReader(in, int64(entry.UncompressedSize64)+1))
	return errors.Join(err, out.Close())
}

// PrebuildOptions configures one shard's prebuild step.
type PrebuildOptions struct {
	Root, Partition, Target, Dir string
	Race, Windows                bool
	Env                          []string
	Output                       io.Writer
}

// PrebuildResult is what the prebuild step leaves for the test step.
type PrebuildResult struct {
	// Dir holds the binary and its recipe; empty when nothing was prepared.
	Dir string
	// Artifact names the shared binary in this workflow run.
	Artifact string
	// Source is "built" (this shard compiled it and shares it), "peer"
	// (another shard shared it), or empty.
	Source  string
	Seconds float64
}

// compileFunc runs go test -c; tests replace it.
type compileFunc func(ctx context.Context, args []string) (string, error)

// Prebuild prepares the test binary of a sharded partition, compiling it or
// adopting the one another shard of this workflow run shared.
func Prebuild(ctx context.Context, opts PrebuildOptions) (PrebuildResult, error) {
	var peer peerFetcher
	if p := githubPeerFromEnv(baseEnv(opts.Env)); p != nil {
		peer = p
	}
	return prebuild(ctx, opts, peer, peerPollInterval, nil)
}

func prebuild(ctx context.Context, opts PrebuildOptions, peer peerFetcher, interval time.Duration, compile compileFunc) (PrebuildResult, error) {
	started := time.Now()
	out := opts.Output
	if out == nil {
		out = os.Stdout
	}
	policy, err := LoadPolicy()
	if err != nil {
		return PrebuildResult{}, err
	}
	parts, err := ParsePartition(opts.Partition, policy)
	if err != nil {
		return PrebuildResult{}, err
	}
	if len(parts) != 1 || parts[0].Count < 2 || policy.Groups[parts[0].Group] == "" {
		fmt.Fprintf(out, "prebuild: %s shares no test binary\n", opts.Partition)
		return PrebuildResult{}, nil
	}
	if opts.Target == "" || opts.Dir == "" {
		return PrebuildResult{}, fmt.Errorf("prebuild needs a target and a directory")
	}
	group := parts[0].Group
	env := baseEnv(opts.Env)
	planner := NewPlanner(opts.Root)
	planner.Env = env
	module, err := planner.exec(ctx, env, "go", "list", "-m")
	if err != nil {
		return PrebuildResult{}, err
	}
	pkg := module + policy.Groups[group]
	// A shard's binary carries the race detector and coverage together, as
	// runPackage builds it.
	flags := testBinaryFlags(opts.Race, opts.Race)
	recipe, err := recipeFor(ctx, planner.Root, env, pkg, flags)
	if err != nil {
		return PrebuildResult{}, err
	}
	name := testBinaryName(group, "", opts.Windows)
	result := PrebuildResult{Artifact: "test-binary-" + group + "-" + opts.Target}
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return result, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return result, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return result, err
	}
	staging, err := os.MkdirTemp(filepath.Dir(dir), "prebuild-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(staging)
	finish := func(source, from string) (PrebuildResult, error) {
		if err := os.Rename(from, dir); err != nil {
			return result, err
		}
		result.Dir, result.Source, result.Seconds = dir, source, time.Since(started).Seconds()
		return result, nil
	}
	// go test -c builds GOMAXPROCS packages at once unless GOFLAGS sets -p.
	fmt.Fprintf(out, "prebuild: %s for %s; build parallelism %d (GOMAXPROCS=%q GOFLAGS=%q, %d CPUs)\n", name, opts.Partition, runtime.GOMAXPROCS(0), envValue(env, "GOMAXPROCS"), recipe.Env["GOFLAGS"], runtime.NumCPU())

	// adopt fetches and verifies a shared binary. A binary for another
	// recipe, or a listing the token may not read, stops the polling.
	polls := 0
	adopt := func() (string, bool) {
		if peer == nil {
			return "", false
		}
		polls++
		into := filepath.Join(staging, fmt.Sprintf("peer-%d", polls))
		if err := os.Mkdir(into, 0700); err != nil {
			fmt.Fprintf(out, "prebuild: %v\n", err)
			return "", false
		}
		found, err := peer.fetch(ctx, result.Artifact, into)
		if err != nil {
			fmt.Fprintf(out, "prebuild: no shared binary: %v\n", err)
			if errors.Is(err, errPeerUnavailable) {
				peer = nil
			}
			return "", false
		}
		if !found {
			return "", false
		}
		_, meta, err := verifyBinary(into, name, recipe)
		if err != nil {
			fmt.Fprintf(out, "prebuild: the shared %s does not match this job: %v; compiling instead\n", result.Artifact, err)
			peer = nil
			return "", false
		}
		fmt.Fprintf(out, "prebuild: adopted %s, built by %s in %.0fs, after %.0fs\n", result.Artifact, meta.Builder, meta.Seconds, time.Since(started).Seconds())
		return into, true
	}
	if into, ok := adopt(); ok {
		return finish("peer", into)
	}

	built := filepath.Join(staging, "built")
	if err := os.Mkdir(built, 0700); err != nil {
		return result, err
	}
	args := append(append([]string{"go", "test", "-c", "-o", filepath.Join(built, name)}, flags...), pkg)
	if compile == nil {
		compile = func(ctx context.Context, args []string) (string, error) {
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			configureProcess(cmd)
			cmd.WaitDelay = 5 * time.Second
			cmd.Dir = planner.Root
			cmd.Env = env
			output, err := cmd.CombinedOutput()
			return string(output), err
		}
	}
	buildCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type outcome struct {
		output string
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		output, err := compile(buildCtx, args)
		done <- outcome{output, err}
	}()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if into, ok := adopt(); ok {
				cancel()
				<-done
				return finish("peer", into)
			}
		case r := <-done:
			if r.err != nil {
				// The test step compiles again and reports the failure
				// with the job's usual evidence.
				fmt.Fprintf(out, "prebuild: compiling %s failed after %.0fs: %v\n%s\n", pkg, time.Since(started).Seconds(), r.err, r.output)
				return result, ctx.Err()
			}
			binary := filepath.Join(built, name)
			sum, err := fileSHA256(binary)
			if err != nil {
				return result, err
			}
			seconds := time.Since(started).Seconds()
			meta, err := json.MarshalIndent(binaryMeta{Recipe: recipe, SHA256: sum, Builder: opts.Target + " " + opts.Partition, Seconds: seconds}, "", "  ")
			if err != nil {
				return result, err
			}
			if err := os.WriteFile(binary+".json", meta, 0600); err != nil {
				return result, err
			}
			fmt.Fprintf(out, "prebuild: built %s in %.0fs; sharing it as %s\n", name, seconds, result.Artifact)
			return finish("built", built)
		case <-ctx.Done():
			cancel()
			<-done
			return result, ctx.Err()
		}
	}
}

// writeStepOutputs appends the prebuild result to the step's outputs.
func writeStepOutputs(env []string, result PrebuildResult) error {
	path := envValue(env, "GITHUB_OUTPUT")
	if path == "" {
		return nil
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(file, "dir=%s\nartifact=%s\nsource=%s\nupload=%t\nseconds=%.0f\n", result.Dir, result.Artifact, result.Source, result.Source == "built", result.Seconds)
	return errors.Join(err, file.Close())
}

// sharedBinary returns the prebuilt binary name in the job's prebuilt
// directory when it was built for exactly this job's recipe.
func (j *job) sharedBinary(name, pkg string, flags []string) (string, error) {
	if j.prebuilt == "" {
		return "", errors.New("no prebuilt directory")
	}
	recipe, err := recipeFor(j.ctx, j.root, j.env, pkg, flags)
	if err != nil {
		return "", err
	}
	binary, meta, err := verifyBinary(j.prebuilt, name, recipe)
	if err != nil {
		return "", err
	}
	j.printf("%s: using the shared test binary built by %s in %.0fs\n", pkg, meta.Builder, meta.Seconds)
	return binary, nil
}
