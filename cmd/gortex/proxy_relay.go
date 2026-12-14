package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/daemon"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	semver "github.com/zzet/gortex/internal/version"
)

const (
	proxyDaemonUnavailableCode = -32098
	proxySessionResetCode      = -32097
)

// proxyToolsListChangedFrame tells the host to re-read tools/list.
const proxyToolsListChangedFrame = "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n"

// proxyDropLogKindsMax bounds the kinds of dropped host frames the relay
// remembers for its rate-limited stderr line. The kind is the method the host
// chose, so past the bound every new kind is logged as "other".
const proxyDropLogKindsMax = 32

// proxyPlanningModeLost names planning mode in the lost-state list when a new
// daemon instance rejected the replayed planning-mode toggle.
const proxyPlanningModeLost = "planning mode"

type proxyFrameEvent struct {
	frame []byte
	err   error
}

// proxyDaemonEvent is one frame or read error from a daemon connection,
// tagged with the connection's generation so events from a replaced
// connection are dropped.
type proxyDaemonEvent struct {
	gen   uint64
	frame []byte
	err   error
}

type proxyPendingRequest struct {
	id                     json.RawMessage
	key                    string
	frame                  []byte
	idempotent             bool
	definitelyNotDelivered bool
	replayed               bool
	// tool is the tool name of a tools/call request, "" for other methods.
	tool string
	// effectTool is the tool whose effect the call has: for a facade call,
	// the legacy tool its operation runs, resolved through the facade
	// table; otherwise tool itself. The write fence and the session-state
	// record classify by it and name it.
	effectTool string
	// planningToggle marks a tools/call that switches planning mode.
	planningToggle bool
	// resetNote asks for the daemon-restart note to be added to the result.
	resetNote bool
	// parkedUntil is set while a replayable read waits for a handoff after
	// the connection that carried it dropped.
	parkedUntil time.Time
	// seq orders requests by arrival, so the relay answers and replays them
	// in the order the host sent them.
	seq uint64
}

// proxyRelayConfig is everything one relay session needs. dial and timings
// default to the package dialer and the named timing constants.
type proxyRelayConfig struct {
	handshake daemon.Handshake
	initial   *daemon.Client
	stdin     io.Reader
	stdout    io.Writer
	stderr    io.Writer
	surface   *gortexmcp.ToolSurface
	orphan    <-chan struct{}
	clientCWD clientCWDProbe
	dial      func(daemon.Handshake) (*daemon.Client, error)
	timings   proxyTimings
	// coldStart builds the catalogue that answers metadata requests while no
	// daemon is connected. Nil answers them with -32098 like any request.
	coldStart func() *gortexmcp.ColdStartCatalog
	// ensure is the daemon check of a session that starts without a client:
	// it may start the daemon or replace an older one, and can take as long
	// as a daemon start. It runs off the relay goroutine, and the first
	// connect attempt waits for it. Nil connects at once.
	ensure func() proxyEnsureOutcome
	// ensureRetry re-runs the daemon check while no daemon connects, after
	// timings.ensureAfter and then every timings.ensureEvery, longer after
	// a daemon it started was soon lost (see backOffEnsure). Nil never
	// re-runs it.
	ensureRetry func() proxyEnsureOutcome
	// events records the session's episodes for doctor. Nil records none.
	events *proxyEventLog
}

// proxyRelayState is owned by the relay goroutine. It never dials and never
// blocks on the daemon for longer than one frame's write deadline; the dialer
// connects and restores in the background and hands over finished clients.
type proxyRelayState struct {
	ctx       context.Context
	handshake daemon.Handshake
	stdout    io.Writer
	stderr    io.Writer
	surface   *gortexmcp.ToolSurface
	// clientCWD reports the host's current directory for stamping onto each
	// tools/call (see stampClientCWD). Nil disables stamping.
	clientCWD clientCWDProbe
	timings   proxyTimings
	dialer    *proxyDialer

	// coldStart builds catalog, the cold-start catalogue. The build runs
	// off the relay goroutine, started by the first metadata request that
	// arrives with no daemon; catalogReady delivers it. The catalogue is
	// dropped at every handoff and rebuilt on the next outage, so a
	// long-lived proxy holds none while connected. catalogFailed is set
	// when the build or an answer panicked: metadata requests then get
	// -32098 like any other request.
	coldStart       func() *gortexmcp.ColdStartCatalog
	catalog         *gortexmcp.ColdStartCatalog
	catalogBuilding bool
	catalogReady    chan proxyCatalogBuild
	catalogFailed   bool
	// catalogWait is set while host frames wait in held for the build.
	// catalogSkip is set when a full queue ended the wait: until the build
	// lands, metadata requests are answered without the catalogue.
	catalogWait bool
	catalogSkip bool
	// coldAnswered is set when the host got a list or handshake answer from
	// the catalogue since the last connect, so the next connect, to the
	// same daemon instance or a new one, tells it to read the list again.
	coldAnswered bool

	// startupHolding is set from a cold start until the first connect
	// attempt resolves or the oldest held frame has waited the startup
	// hold. Host frames are queued in held in arrival order while it or
	// catalogWait is set (see holding), so a daemon that is about to answer
	// gets the real initialize.
	startupHolding bool
	held           [][]byte
	holdTimer      *time.Timer

	client *daemon.Client
	// connGen identifies the current connection; daemon events carry the
	// generation of the connection they were read from.
	connGen    uint64
	connCancel context.CancelFunc
	events     chan proxyDaemonEvent
	// everConnected is false until the first connection, so the first
	// connect after a cold start is not reported as a restart.
	everConnected bool
	// lastErr is the latest connection loss or failed attempt, used to
	// describe the outage in -32098 replies.
	lastErr error
	// lastKick is when a disconnected request last cut the dialer's backoff
	// short.
	lastKick time.Time
	// mismatch is set while the reachable daemon speaks an incompatible
	// protocol. Requests are then answered with the non-retryable form of
	// -32098 that names the action that fixes it. It ends only when a
	// compatible daemon connects.
	mismatch *daemonIdentity
	// ensurePending is set while the startup daemon check runs; ensureDone
	// delivers its outcome. No connect attempt is made before it.
	ensurePending bool
	ensureDone    chan proxyEnsureOutcome
	// startNeeded is set when the startup check found no daemon and none
	// will be started for this session, because autostart is off or the
	// user stopped the daemon: -32098 then tells the host to start it, with
	// startCommand.
	startNeeded  bool
	startCommand string
	// mismatchReachable is set while the last connect attempt reached the
	// incompatible daemon; a later attempt that finds no daemon clears it.
	mismatchReachable bool
	// ensureJobs counts the daemon checks still running, which the relay
	// waits for, up to timings.ensureExitWait, before it returns.
	ensureJobs sync.WaitGroup
	// ensureRetry, ensureTimer and ensureRetryDone run the daemon check
	// again while no daemon connects; ensureFailedLogged keeps a failed
	// start to one event per outage.
	ensureRetry        func() proxyEnsureOutcome
	ensureTimer        *time.Timer
	ensureRetryDone    chan proxyEnsureOutcome
	ensureFailedLogged bool
	// ensureDelay is the backed-off wait before the next check, or zero
	// (see backOffEnsure). ensureRan is set once a re-run starts in the
	// current outage. connAt is when the current connection was made, and
	// connWatched is set when it reached a new daemon after such a re-run.
	ensureDelay time.Duration
	ensureRan   bool
	connAt      time.Time
	connWatched bool

	pending        map[string]*proxyPendingRequest
	pendingSeq     uint64
	daemonInstance string

	// stateGen counts changes to the protocol state below; a restored client
	// for an older generation is discarded.
	stateGen    uint64
	initialize  []byte
	initialized []byte
	planning    []byte
	// planningUnknown is set when a planning-mode toggle was in flight as
	// the connection dropped and was answered delivery unknown: the
	// daemon's mode is not known. Nothing is replayed; after a new daemon
	// instance takes over, planning mode is reported lost and the write
	// fence is armed. A later successful toggle clears it.
	planningUnknown bool

	// modern is set once the host speaks MCP 2026-07-28: it sent
	// server/discover or subscriptions/listen, or a request whose _meta
	// names a 2026-07-28 protocol version. Such a host gets only the
	// notifications its listen opted in to.
	modern bool
	// listen is the host's open subscriptions/listen request, re-opened
	// under the host's own id on every connect. listenID and listenKey are
	// its id and the id's canonical key.
	listen    []byte
	listenID  json.RawMessage
	listenKey string
	// listenFilter is the filter last established for the listen, by the
	// daemon or by the proxy's own acknowledgement. listenAcked is set once
	// the host holds an acknowledgement, so the daemon's acknowledgement of
	// a re-open is not forwarded again.
	listenFilter mcpgo.SubscriptionFilter
	listenAcked  bool
	// listenNarrowLogged limits the stderr line about a re-opened listen
	// that the daemon established with fewer notification types to one.
	listenNarrowLogged bool

	// sessionWrites names the tools whose successful calls left session
	// state on the current daemon instance that a new instance cannot get
	// back (see proxySessionStateTool).
	sessionWrites map[string]bool
	// fenceLost is non-empty while the write fence is armed: the next
	// mutating call is refused once with -32097, naming this lost state.
	fenceLost []string
	// The first forwarded tools/call result after a restart carries a note
	// naming what was lost and what was restored.
	noteArmed    bool
	noteLost     []string
	noteRestored bool

	parkTimer *time.Timer

	lastResetAt  time.Time
	resetPending bool
	resetFrom    string
	resetTimer   *time.Timer

	dropLogged map[string]time.Time

	// eventLog records exits, disconnects, mismatches and failed daemon
	// starts, once per episode.
	eventLog *proxyEventLog
	// exitCause names why the relay is returning, for the exit event.
	exitCause string
}

func relayProxySession(
	ctx context.Context,
	h daemon.Handshake,
	initial *daemon.Client,
	stdin io.Reader,
	stdout, stderr io.Writer,
	surface *gortexmcp.ToolSurface,
	orphan <-chan struct{},
) error {
	return relayProxySessionWithClientCWD(ctx, h, initial, stdin, stdout, stderr, surface, orphan, nil)
}

// relayProxySessionWithClientCWD is relayProxySession with a probe for the
// host's current directory, stamped onto every tools/call so the daemon
// follows a host that changes directory mid-session.
func relayProxySessionWithClientCWD(
	ctx context.Context,
	h daemon.Handshake,
	initial *daemon.Client,
	stdin io.Reader,
	stdout, stderr io.Writer,
	surface *gortexmcp.ToolSurface,
	orphan <-chan struct{},
	clientCWD clientCWDProbe,
) error {
	return relayProxySessionWithConfig(ctx, proxyRelayConfigFor(h, initial, stdin, stdout, stderr, surface, orphan, clientCWD))
}

// proxyRelayConfigFor is the relay configuration of a session that starts
// with a connected daemon client.
func proxyRelayConfigFor(
	h daemon.Handshake,
	initial *daemon.Client,
	stdin io.Reader,
	stdout, stderr io.Writer,
	surface *gortexmcp.ToolSurface,
	orphan <-chan struct{},
	clientCWD clientCWDProbe,
) proxyRelayConfig {
	return proxyRelayConfig{
		handshake: h,
		initial:   initial,
		stdin:     stdin,
		stdout:    stdout,
		stderr:    stderr,
		surface:   surface,
		orphan:    orphan,
		clientCWD: clientCWD,
		dial:      dialDaemon,
		timings:   defaultProxyTimings(),
		coldStart: proxyColdStartCatalog(h),
	}
}

// relayProxySessionWithConfig relays one MCP stdio session to the daemon. It
// returns only on stdin EOF, orphan detection, context cancellation, or a
// stdout write error; a lost daemon is reconnected in the background.
func relayProxySessionWithConfig(ctx context.Context, cfg proxyRelayConfig) (err error) {
	relayCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	dial := cfg.dial
	if dial == nil {
		dial = dialDaemon
	}
	if cfg.timings == (proxyTimings{}) {
		cfg.timings = defaultProxyTimings()
	}
	state := &proxyRelayState{
		ctx:           relayCtx,
		handshake:     cfg.handshake,
		stdout:        cfg.stdout,
		stderr:        cfg.stderr,
		surface:       cfg.surface,
		clientCWD:     cfg.clientCWD,
		timings:       cfg.timings,
		dialer:        newProxyDialer(cfg.handshake, dial, cfg.timings),
		coldStart:     cfg.coldStart,
		events:        make(chan proxyDaemonEvent, 16),
		catalogReady:  make(chan proxyCatalogBuild, 1),
		pending:       make(map[string]*proxyPendingRequest),
		sessionWrites: make(map[string]bool),
		dropLogged:    make(map[string]time.Time),
		eventLog:      cfg.events,
		ensureRetry:   cfg.ensureRetry,
	}
	go state.dialer.run(relayCtx)
	defer state.joinEnsure()
	defer state.stopTimers()
	defer state.closeClient()
	defer func() {
		cause := state.exitCause
		if cause == "" {
			// Every other return is a failed write to the host's stdout.
			cause = "stdout_error"
		}
		state.recordEvent(proxyEventExit, cause, "")
	}()

	if cfg.initial != nil {
		state.install(cfg.initial)
		state.daemonInstance = cfg.initial.Ack.DaemonInstance
	} else {
		state.startupHolding = state.timings.startupHold > 0
		if cfg.ensure != nil {
			done := make(chan proxyEnsureOutcome, 1)
			state.ensurePending = true
			state.ensureDone = done
			state.startEnsure(done, cfg.ensure)
		} else {
			state.requestConnect()
		}
	}

	inbound := streamProxyFrames(relayCtx, cfg.stdin)
	for {
		select {
		case event, ok := <-inbound:
			if !ok {
				state.exitCause = "stdin_eof"
				return nil
			}
			if event.err != nil {
				if errors.Is(event.err, io.EOF) {
					state.exitCause = "stdin_eof"
					return nil
				}
				state.exitCause = "stdin_error"
				return event.err
			}
			if state.holding() {
				if err := state.hold(event.frame); err != nil {
					return err
				}
				continue
			}
			if err := state.handleHostFrame(event.frame); err != nil {
				return err
			}

		case event := <-state.events:
			if err := state.handleDaemonEvent(event); err != nil {
				return err
			}

		case result := <-state.dialer.results:
			if err := state.handleDialResult(result); err != nil {
				return err
			}
			// The first attempt resolved, and a connected daemon answers
			// metadata itself: forward the held frames to the daemon, or
			// answer them as unavailable.
			state.startupHolding = false
			if state.client != nil {
				state.catalogWait = false
			}
			if err := state.settleHold(); err != nil {
				return err
			}

		case outcome := <-state.ensureDone:
			state.ensureDone = nil
			state.applyEnsure(outcome)

		case <-timerChan(state.ensureTimer):
			state.ensureTimer = nil
			state.runEnsureRetry()

		case outcome := <-state.ensureRetryDone:
			state.ensureRetryDone = nil
			state.applyEnsureRetry(outcome)

		case build := <-state.catalogReady:
			if err := state.finishCatalog(build); err != nil {
				return err
			}

		case <-timerChan(state.holdTimer):
			state.holdTimer = nil
			state.startupHolding = false
			if err := state.settleHold(); err != nil {
				return err
			}

		case <-timerChan(state.parkTimer):
			state.parkTimer = nil
			if err := state.expireParked(); err != nil {
				return err
			}

		case <-timerChan(state.resetTimer):
			state.resetTimer = nil
			if err := state.flushReset(); err != nil {
				return err
			}

		case <-cfg.orphan:
			state.exitCause = "orphaned"
			return nil
		case <-ctx.Done():
			state.exitCause = "ctx_cancelled"
			return nil
		}
	}
}

func timerChan(t *time.Timer) <-chan time.Time {
	if t == nil {
		return nil
	}
	return t.C
}

func (s *proxyRelayState) stopTimers() {
	if s.parkTimer != nil {
		s.parkTimer.Stop()
		s.parkTimer = nil
	}
	if s.resetTimer != nil {
		s.resetTimer.Stop()
		s.resetTimer = nil
	}
	if s.holdTimer != nil {
		s.holdTimer.Stop()
		s.holdTimer = nil
	}
	if s.ensureTimer != nil {
		s.ensureTimer.Stop()
		s.ensureTimer = nil
	}
}

// holding reports whether host frames are queued instead of handled: during
// the startup hold, or while a metadata request waits for the cold-start
// catalogue.
func (s *proxyRelayState) holding() bool {
	return s.startupHolding || s.catalogWait
}

// hold queues a host frame. The startup hold for every frame ends when the
// oldest has waited startupHold; the catalogue wait ends when the build
// lands. A full queue ends both at once.
func (s *proxyRelayState) hold(frame []byte) error {
	if len(s.held) >= proxyStartupQueueMax {
		s.startupHolding = false
		if s.catalogWait {
			s.catalogWait = false
			s.catalogSkip = true
		}
		if err := s.releaseHold(); err != nil {
			return err
		}
		return s.handleHostFrame(frame)
	}
	s.held = append(s.held, frame)
	if s.startupHolding && s.holdTimer == nil {
		s.holdTimer = time.NewTimer(s.timings.startupHold)
	}
	return nil
}

// settleHold handles the held frames once nothing holds them any more.
func (s *proxyRelayState) settleHold() error {
	if s.holding() || len(s.held) == 0 {
		return nil
	}
	return s.releaseHold()
}

// releaseHold handles the held frames in arrival order: forwarded when a
// daemon is connected, otherwise answered as unavailable (metadata requests
// from the cold-start catalogue). A frame that starts a wait for the
// catalogue is queued again, and every frame after it with it.
func (s *proxyRelayState) releaseHold() error {
	if s.holdTimer != nil {
		s.holdTimer.Stop()
		s.holdTimer = nil
	}
	held := s.held
	s.held = nil
	for i, frame := range held {
		if s.holding() {
			s.held = append(s.held, held[i:]...)
			return nil
		}
		if err := s.handleHostFrame(frame); err != nil {
			return err
		}
	}
	return nil
}

func (s *proxyRelayState) handleHostFrame(frame []byte) error {
	if s.surface != nil && s.surface.Active() {
		if reply, gated := gateToolCallFrame(frame, s.surface); gated {
			return s.writeHost(reply)
		}
	}
	original := frame
	frame = stampClientCWD(frame, liveClientCWD(s.clientCWD))
	// The one parse of this frame on the relay; everything below reads it.
	parsed := parseProxyHostFrame(frame)
	if s.waitForCatalog(parsed) {
		// Held before anything is recorded, so handling it later counts
		// it once.
		s.held = append(s.held, original)
		return nil
	}
	s.noteProtocolFrame(frame, parsed)
	s.noteListenCancel(parsed)
	if parsed.method == "subscriptions/listen" {
		if handled, err := s.openListen(frame, parsed); handled || err != nil {
			return err
		}
	}
	pending, hasID := parsed.pending(frame)
	if s.client == nil {
		return s.answerDisconnected(frame, parsed.method, pending, hasID)
	}
	if hasID && len(s.fenceLost) > 0 && pending.tool != "" && daemon.IsMutating(pending.effectTool) {
		lost := s.fenceLost
		s.fenceLost = nil
		return s.writeSessionReset(pending.id, lost)
	}
	if hasID {
		if s.noteArmed && pending.tool != "" {
			pending.resetNote = true
			s.noteArmed = false
		}
		s.pendingSeq++
		pending.seq = s.pendingSeq
		s.pending[pending.key] = pending
	}
	n, err := s.writeDaemon(frame)
	if err == nil {
		return nil
	}
	if hasID && n == 0 {
		// No byte reached the old socket. Mutations are still never replayed
		// automatically, but the error may tell the host that an explicit
		// retry is safe.
		pending.definitelyNotDelivered = true
	}
	return s.lose(err)
}

// answerDisconnected answers a host frame that arrived with no daemon
// connection. Requests are answered at once and wake the dialer;
// notifications and replies to daemon requests are dropped.
func (s *proxyRelayState) answerDisconnected(frame []byte, method string, pending *proxyPendingRequest, hasID bool) error {
	if !hasID {
		s.logDropped(method)
		return nil
	}
	if method == "ping" {
		return s.writeHost(append(jsonRPCResult(pending.id, map[string]any{}), '\n'))
	}
	if s.mismatch != nil {
		return s.writeMismatch(pending.id, false)
	}
	if answered, err := s.answerCold(frame, method); answered || err != nil {
		return err
	}
	s.kickDialer()
	return s.writeUnavailable(pending.id, s.outageCause(), true, false)
}

// waitForCatalog reports whether a host request must wait for the
// cold-start catalogue: it is a metadata request, no daemon is connected,
// and the catalogue is not built yet. It starts the build and the wait.
func (s *proxyRelayState) waitForCatalog(parsed proxyHostFrame) bool {
	if s.client != nil || s.mismatch != nil || s.coldStart == nil || s.catalog != nil ||
		s.catalogFailed || s.catalogSkip || !parsed.idOK || !gortexmcp.ColdStartMethod(parsed.method) {
		return false
	}
	s.startCatalogBuild()
	s.catalogWait = true
	return true
}

// proxyCatalogBuild is the outcome of one cold-start catalogue build.
type proxyCatalogBuild struct {
	catalog *gortexmcp.ColdStartCatalog
	err     error
	took    time.Duration
}

// startCatalogBuild builds the cold-start catalogue on its own goroutine, so
// host frames, daemon frames and the dialer's handover keep moving while it
// registers every tool.
func (s *proxyRelayState) startCatalogBuild() {
	if s.catalogBuilding {
		return
	}
	s.catalogBuilding = true
	build, ready := s.coldStart, s.catalogReady
	go func() { ready <- buildProxyColdCatalog(build) }()
}

// buildProxyColdCatalog runs build and turns a panic into an error, so a
// broken catalogue costs the host its cold answers, not its MCP connection.
func buildProxyColdCatalog(build func() *gortexmcp.ColdStartCatalog) (result proxyCatalogBuild) {
	started := time.Now()
	defer func() {
		if recovered := recover(); recovered != nil {
			result = proxyCatalogBuild{err: fmt.Errorf("panic: %v", recovered)}
		}
		result.took = time.Since(started)
	}()
	result.catalog = build()
	if result.catalog == nil {
		result.err = errors.New("the build returned no catalogue")
	}
	return result
}

// finishCatalog takes the finished build and handles the frames that waited
// for it.
func (s *proxyRelayState) finishCatalog(build proxyCatalogBuild) error {
	s.catalogBuilding = false
	s.catalogWait = false
	s.catalogSkip = false
	if build.err != nil {
		s.failCatalog("build", build.err)
		return s.settleHold()
	}
	if s.stderr != nil {
		fmt.Fprintf(s.stderr, "[gortex mcp] daemon unavailable; cold-start catalogue built in %s\n", build.took.Round(time.Millisecond))
	}
	if s.client != nil {
		// A daemon connected while it built: it answers metadata itself.
		build.catalog.Close()
		return s.settleHold()
	}
	s.catalog = build.catalog
	return s.settleHold()
}

// failCatalog retires the cold-start catalogue for the rest of the process:
// a panic in it is not transient. Metadata requests then get -32098.
func (s *proxyRelayState) failCatalog(stage string, cause error) {
	s.dropCatalog()
	s.catalogFailed = true
	if s.stderr != nil {
		fmt.Fprintf(s.stderr, "[gortex mcp] cold-start catalogue %s failed (%v); metadata requests get -32098 until the daemon connects\n", stage, cause)
	}
}

// dropCatalog releases the cold-start catalogue. The next metadata request
// with no daemon builds a new one.
func (s *proxyRelayState) dropCatalog() {
	if s.catalog != nil {
		s.catalog.Close()
		s.catalog = nil
	}
}

// answerProxyColdCatalog asks the catalogue for a reply and turns a panic
// into an error.
func answerProxyColdCatalog(catalog *gortexmcp.ColdStartCatalog, frame []byte) (reply []byte, ok bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			reply, ok, err = nil, false, fmt.Errorf("panic: %v", recovered)
		}
	}()
	reply, ok = catalog.Answer(frame)
	return reply, ok, nil
}

// answerCold answers a metadata request from the cold-start catalogue.
// answered is false when there is no catalogue, it does not answer the
// method, or it failed.
func (s *proxyRelayState) answerCold(frame []byte, method string) (answered bool, err error) {
	if s.catalog == nil || !gortexmcp.ColdStartMethod(method) {
		return false, nil
	}
	reply, ok, answerErr := answerProxyColdCatalog(s.catalog, frame)
	if answerErr != nil {
		s.failCatalog("answer", answerErr)
		return false, nil
	}
	if !ok {
		return false, nil
	}
	switch method {
	case "initialize", "server/discover", "tools/list":
		s.coldAnswered = true
	}
	reply = append(reply, '\n')
	if s.surface != nil && s.surface.Active() {
		reply = filterToolsListFrame(reply, s.surface)
	}
	return true, s.writeHost(reply)
}

func (s *proxyRelayState) logDropped(method string) {
	if s.stderr == nil {
		return
	}
	kind := method
	if kind == "" {
		kind = "reply"
	}
	if len(kind) > 64 {
		kind = kind[:64]
	}
	if _, known := s.dropLogged[kind]; !known && len(s.dropLogged) >= proxyDropLogKindsMax {
		kind = "other"
	}
	now := time.Now()
	if last, ok := s.dropLogged[kind]; ok && now.Sub(last) < s.timings.dropLogInterval {
		return
	}
	s.dropLogged[kind] = now
	fmt.Fprintf(s.stderr, "[gortex mcp] daemon unavailable; dropped host %q (further drops of this kind are not logged for %s)\n", kind, s.timings.dropLogInterval)
}

func (s *proxyRelayState) handleDaemonEvent(event proxyDaemonEvent) error {
	if s.client == nil || event.gen != s.connGen {
		// From a connection that was already replaced: its requests have
		// been answered, so a late reply must not reach the host twice.
		return nil
	}
	if event.err != nil {
		return s.lose(event.err)
	}
	return s.forwardDaemonFrame(event.frame)
}

// forwardDaemonFrame completes the request a daemon frame answers, tracks the
// listen, and writes the frame to the host.
func (s *proxyRelayState) forwardDaemonFrame(frame []byte) error {
	out := frame
	if key, ok := responseIDKey(frame); ok {
		if pending, found := s.pending[key]; found {
			delete(s.pending, key)
			out = s.completeRequest(pending, frame)
		} else if s.listen != nil && key == s.listenKey {
			// The daemon closed or rejected the listen: the stream ends.
			s.clearListen()
		}
	} else if s.listen != nil && bytes.Contains(frame, proxyListenAckMethod) {
		if key, isAck := proxyListenAckKey(frame); isAck && key == s.listenKey {
			s.listenAcked = true
			s.listenFilter = proxyFrameSubscriptionFilter(frame)
		}
	}
	if s.surface != nil && s.surface.Active() {
		out = filterToolsListFrame(out, s.surface)
	}
	return s.writeHost(out)
}

// completeRequest records what a finished tools/call changed in the daemon's
// session and adds the restart note when it is due. It returns the frame to
// forward.
func (s *proxyRelayState) completeRequest(pending *proxyPendingRequest, response []byte) []byte {
	if pending.tool == "" {
		return response
	}
	// Only calls that change what a restart loses need their outcome; other
	// results, the bulk of traffic and the largest frames, are not parsed.
	switch {
	case pending.planningToggle:
		if proxyToolCallSucceeded(response) {
			s.planningUnknown = false
			if proxyPlanningToggleEditing(pending.frame) {
				// A new daemon instance starts in editing mode: there is
				// nothing to replay and nothing a restart can lose.
				s.planning = nil
			} else {
				s.planning = append([]byte(nil), pending.frame...)
			}
			s.stateGen++
		}
	case proxySessionStateTool(pending.effectTool):
		if proxyToolCallSucceeded(response) {
			s.sessionWrites[pending.effectTool] = true
		}
	}
	if pending.resetNote {
		if noted, ok := appendProxyResetNote(response, s.resetNoteText()); ok {
			return noted
		}
		// No result to carry the note: keep it for the next call.
		s.noteArmed = true
	}
	return response
}

func (s *proxyRelayState) handleDialResult(result proxyDialResult) error {
	if result.client == nil {
		if result.err == nil || s.client != nil {
			return nil
		}
		s.lastErr = result.err
		if errors.Is(result.err, daemon.ErrProtocolVersionMismatch) {
			s.mismatchReachable = true
			return s.enterMismatch(daemonIdentityFromMismatch(result.err))
		}
		// A mismatch stays until a compatible daemon connects: when the
		// incompatible daemon merely went away, the action it names still
		// brings up a daemon this binary can use. The autostart re-run may
		// now start one (runEnsureRetry).
		s.mismatchReachable = false
		return nil
	}
	// Every restored client gets exactly one verdict; the dialer waits for
	// it before it dials again.
	if s.client != nil {
		_ = result.client.Close()
		s.dialer.stopDialing()
		return nil
	}
	if result.stateGen != s.stateGen {
		// Restored from protocol state the host has since changed.
		_ = result.client.Close()
		s.requestConnect()
		s.dialer.dialAgain()
		return nil
	}
	// The verdict goes before the handoff: a loss during the handoff asks
	// for a new connection, and that request must not be dropped as stale.
	s.dialer.stopDialing()
	return s.handoff(result)
}

// handoff makes a restored client the live connection. It writes, in order:
// frames the daemon sent during the restore, the restart notifications, and
// the answers for reads parked by the outage.
func (s *proxyRelayState) handoff(result proxyDialResult) error {
	previous := s.daemonInstance
	firstConnect := !s.everConnected
	coldAnswered := s.coldAnswered
	s.coldAnswered = false
	s.dropCatalog()
	s.install(result.client)
	s.daemonInstance = result.client.Ack.DaemonInstance
	s.connWatched = s.ensureRan && !result.preserved
	s.ensureRan = false
	logProxyConnection(s.stderr, result.client, !firstConnect)
	if firstConnect && s.stderr != nil {
		if warn := daemonSkewWarning(result.client.Ack.DaemonVersion, canonicalVersion()); warn != "" {
			fmt.Fprintln(s.stderr, "[gortex mcp] "+warn)
		}
	}
	modern := s.modernSession()
	for _, frame := range result.prelude {
		if modern && proxyUnsolicitedNotification(frame) {
			continue
		}
		if err := s.writeHost(frame); err != nil {
			return err
		}
	}
	if err := s.applyListenReopen(result); err != nil {
		return err
	}
	if result.preserved {
		// The session survived, but a host that read the cold-start list
		// meanwhile holds a list without the daemon's promotions, repo
		// tools and planning filter: it reads the list again.
		if coldAnswered {
			if err := s.writeListChanged(); err != nil {
				return err
			}
		}
		return s.replayParked()
	}
	if firstConnect {
		// A host that read the cold-start list or handshake reads the
		// daemon's list again.
		if coldAnswered {
			if err := s.writeListChanged(); err != nil {
				return err
			}
		}
	} else {
		s.beginReset(result.planningRestored)
		if err := s.notifyReset(previous); err != nil {
			return err
		}
	}
	return s.answerParkedWithReset()
}

func (s *proxyRelayState) install(client *daemon.Client) {
	s.connGen++
	s.client = client
	s.connAt = time.Now()
	s.everConnected = true
	s.lastErr = nil
	s.mismatch = nil
	s.startNeeded = false
	s.mismatchReachable = false
	s.ensureFailedLogged = false
	if s.ensureTimer != nil {
		s.ensureTimer.Stop()
		s.ensureTimer = nil
	}
	connCtx, cancel := context.WithCancel(s.ctx)
	s.connCancel = cancel
	go readProxyDaemonFrames(connCtx, client, s.connGen, s.events)
}

func (s *proxyRelayState) closeClient() {
	if s.connCancel != nil {
		s.connCancel()
		s.connCancel = nil
	}
	if s.client != nil {
		_ = s.client.Close()
	}
	s.client = nil
}

// requestConnect asks the dialer for a connection restored from the current
// protocol state, replacing any request it has not picked up yet. While the
// startup daemon check runs it does nothing: applyEnsure asks once it is done.
func (s *proxyRelayState) requestConnect() {
	if s.ensurePending {
		return
	}
	snapshot := proxyRestoreSnapshot{
		stateGen:         s.stateGen,
		initialize:       s.initialize,
		initialized:      s.initialized,
		planning:         s.planning,
		listen:           s.listen,
		previousInstance: s.daemonInstance,
	}
	select {
	case <-s.dialer.want:
	default:
	}
	select {
	case s.dialer.want <- snapshot:
	default:
	}
}

// kickDialer cuts the dialer's backoff short, at most once per minimum
// backoff, so a host retrying in a loop does not turn every request into a
// dial (each one a full handshake timeout against a wedged daemon).
func (s *proxyRelayState) kickDialer() {
	now := time.Now()
	if !s.lastKick.IsZero() && now.Sub(s.lastKick) < s.timings.backoffMin {
		return
	}
	s.lastKick = now
	select {
	case s.dialer.kick <- struct{}{}:
	default:
	}
}

// proxyWriteChunk is the most the relay writes to the daemon under one write
// deadline. The deadline is renewed per chunk, so it bounds the time without
// progress, not the time a large frame takes on a slow but live daemon.
const proxyWriteChunk = 64 << 10

// writeDaemon writes one frame in chunks, each under a fresh write deadline.
// A timeout, meaning no chunk was taken for the whole deadline, is a lost
// connection like any other write error.
func (s *proxyRelayState) writeDaemon(frame []byte) (int, error) {
	conn := s.client.Conn
	if conn == nil {
		return 0, io.ErrClosedPipe
	}
	written := 0
	for len(frame) > 0 {
		chunk := frame
		if len(chunk) > proxyWriteChunk {
			chunk = chunk[:proxyWriteChunk]
		}
		if s.timings.writeDeadline > 0 {
			_ = conn.SetWriteDeadline(time.Now().Add(s.timings.writeDeadline))
		}
		n, err := writeProxyFrame(conn, chunk)
		written += n
		frame = frame[n:]
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func (s *proxyRelayState) writeHost(frame []byte) error {
	_, err := writeProxyFrame(s.stdout, frame)
	return err
}

// lose handles a dropped daemon connection. In-flight requests that are not
// replayable are answered at once and never re-sent; replayable reads are
// parked until the next handoff or the replay hold. The dialer reconnects in
// the background.
func (s *proxyRelayState) lose(cause error) error {
	if err := s.deliverBufferedFrames(); err != nil {
		return err
	}
	s.recordEvent(proxyEventDisconnect, proxyEventCause(cause, "read_error"), "")
	s.backOffEnsure(time.Since(s.connAt))
	s.closeClient()
	s.lastErr = cause
	if s.stderr != nil {
		fmt.Fprintf(s.stderr, "[gortex mcp] daemon connection lost (%v); keeping MCP stdio active and reconnecting\n", cause)
	}
	now := time.Now()
	for _, pending := range s.pendingInOrder() {
		if pending.idempotent && !pending.replayed {
			if pending.parkedUntil.IsZero() {
				pending.parkedUntil = now.Add(s.timings.replayHold)
			}
			continue
		}
		retryable := pending.idempotent || pending.definitelyNotDelivered
		deliveryUnknown := !pending.definitelyNotDelivered
		delete(s.pending, pending.key)
		s.rearmNote(pending)
		if pending.planningToggle && deliveryUnknown {
			// The toggle may or may not have run: never replay a mode the
			// host was not told it got, and fail safe after a restart.
			s.planning = nil
			s.planningUnknown = true
			s.stateGen++
		}
		if err := s.writeUnavailable(pending.id, cause, retryable, deliveryUnknown); err != nil {
			return err
		}
	}
	s.armParkTimer()
	s.requestConnect()
	s.armEnsureRetry(s.ensureWait(s.timings.ensureAfter))
	return nil
}

// deliverBufferedFrames forwards the frames the current connection's reader
// has already buffered, before the connection is dropped. A loss found on the
// write side, such as a write deadline, can leave replies there: the result
// of an edit sent earlier is the host's real answer, not a delivery-unknown
// error.
func (s *proxyRelayState) deliverBufferedFrames() error {
	if s.client == nil {
		return nil
	}
	for {
		select {
		case event := <-s.events:
			if event.gen != s.connGen || event.err != nil {
				continue
			}
			if err := s.forwardDaemonFrame(event.frame); err != nil {
				return err
			}
		default:
			return nil
		}
	}
}

// rearmNote keeps the restart note for the next call when the call that was
// to carry it is answered by the proxy instead.
func (s *proxyRelayState) rearmNote(pending *proxyPendingRequest) {
	if pending.resetNote {
		s.noteArmed = true
	}
}

// pendingInOrder returns the requests in flight in the order the host sent
// them.
func (s *proxyRelayState) pendingInOrder() []*proxyPendingRequest {
	out := make([]*proxyPendingRequest, 0, len(s.pending))
	for _, pending := range s.pending {
		out = append(out, pending)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].seq < out[j].seq })
	return out
}

// parked returns the parked reads in the order the host sent them.
func (s *proxyRelayState) parked() []*proxyPendingRequest {
	var out []*proxyPendingRequest
	for _, pending := range s.pendingInOrder() {
		if !pending.parkedUntil.IsZero() {
			out = append(out, pending)
		}
	}
	return out
}

func (s *proxyRelayState) armParkTimer() {
	if s.parkTimer != nil {
		s.parkTimer.Stop()
		s.parkTimer = nil
	}
	var earliest time.Time
	for _, pending := range s.parked() {
		if earliest.IsZero() || pending.parkedUntil.Before(earliest) {
			earliest = pending.parkedUntil
		}
	}
	if !earliest.IsZero() {
		s.parkTimer = time.NewTimer(time.Until(earliest))
	}
}

// expireParked answers the parked reads whose replay hold has passed.
func (s *proxyRelayState) expireParked() error {
	now := time.Now()
	for _, pending := range s.parked() {
		if pending.parkedUntil.After(now) {
			continue
		}
		delete(s.pending, pending.key)
		s.rearmNote(pending)
		if err := s.writeUnavailable(pending.id, s.outageCause(), true, true); err != nil {
			return err
		}
	}
	s.armParkTimer()
	return nil
}

// replayParked re-sends parked reads to the same daemon instance, which
// deduplicates a request it already answered. Each is replayed once.
func (s *proxyRelayState) replayParked() error {
	for _, pending := range s.parked() {
		pending.parkedUntil = time.Time{}
		pending.replayed = true
		n, err := s.writeDaemon(pending.frame)
		if err != nil {
			if n == 0 {
				pending.definitelyNotDelivered = true
			}
			return s.lose(err)
		}
	}
	s.armParkTimer()
	return nil
}

// answerParkedWithReset refuses parked reads after a new daemon instance took
// over: they were not executed there, and the session they ran in is gone.
func (s *proxyRelayState) answerParkedWithReset() error {
	for _, pending := range s.parked() {
		delete(s.pending, pending.key)
		if err := s.writeSessionReset(pending.id, nil); err != nil {
			return err
		}
	}
	s.armParkTimer()
	return nil
}

// beginReset records what a new daemon instance lost: the session state of
// every effectful call that succeeded on the old one, and planning mode when
// its replay was rejected. Lost state arms the write fence; every restart
// arms the note.
func (s *proxyRelayState) beginReset(planningRestored bool) {
	lostSet := make(map[string]bool, len(s.fenceLost)+len(s.sessionWrites)+1)
	for _, name := range s.fenceLost {
		lostSet[name] = true
	}
	for name := range s.sessionWrites {
		lostSet[name] = true
	}
	if (len(s.planning) > 0 && !planningRestored) || s.planningUnknown {
		lostSet[proxyPlanningModeLost] = true
	}
	// The new instance starts in editing mode; the fence covers the gap
	// until the host sets the mode again.
	s.planningUnknown = false
	lost := make([]string, 0, len(lostSet))
	for name := range lostSet {
		lost = append(lost, name)
	}
	sort.Strings(lost)

	s.sessionWrites = make(map[string]bool)
	s.fenceLost = nil
	if len(lost) > 0 {
		s.fenceLost = lost
	}
	s.noteArmed = true
	s.noteLost = lost
	s.noteRestored = len(s.planning) > 0 && planningRestored
}

func (s *proxyRelayState) resetNoteText() string {
	var parts []string
	if len(s.noteLost) > 0 {
		parts = append(parts, "lost: "+strings.Join(s.noteLost, ", "))
	}
	if s.noteRestored {
		parts = append(parts, "restored: planning mode")
	}
	text := "Gortex daemon restarted; session state was reset"
	if len(parts) > 0 {
		text += " (" + strings.Join(parts, "; ") + ")"
	}
	return text + ". Re-orient before relying on earlier context."
}

// modernSession reports whether the host opened the session with
// server/discover (MCP 2026-07-28). Such a host receives only the
// notifications its subscriptions/listen opted in to.
func (s *proxyRelayState) modernSession() bool {
	return s.modern || peekFrameMethod(s.initialize) == "server/discover"
}

// notifyReset tells the host that the daemon restarted: an initialize-era
// host gets the reset message and tools/list_changed, a 2026-07-28 host only
// what its listen opted in to. Sets of notifications are at least
// resetCoalesce apart; a restart inside the gap is reported by one trailing
// set when the gap ends.
func (s *proxyRelayState) notifyReset(previous string) error {
	if !s.resetPending {
		s.resetFrom = previous
	}
	if s.resetPending {
		return nil
	}
	if !s.lastResetAt.IsZero() {
		if wait := s.timings.resetCoalesce - time.Since(s.lastResetAt); wait > 0 {
			s.resetPending = true
			s.resetTimer = time.NewTimer(wait)
			return nil
		}
	}
	return s.flushReset()
}

func (s *proxyRelayState) flushReset() error {
	if s.resetTimer != nil {
		s.resetTimer.Stop()
		s.resetTimer = nil
	}
	s.resetPending = false
	s.lastResetAt = time.Now()
	previous := s.resetFrom
	s.resetFrom = ""
	return s.writeResetNotifications(previous, s.daemonInstance)
}

func (s *proxyRelayState) noteProtocolFrame(frame []byte, parsed proxyHostFrame) {
	if !s.modern && parsed.protocolVersion != "" && mcpgo.IsModernProtocol(parsed.protocolVersion) {
		s.modern = true
	}
	switch parsed.method {
	case "initialize", "server/discover":
		s.initialize = append([]byte(nil), frame...)
	case "notifications/initialized":
		s.initialized = append([]byte(nil), frame...)
	default:
		return
	}
	s.stateGen++
	if s.client == nil {
		s.requestConnect()
	}
}

func (s *proxyRelayState) writeResetNotifications(previous, current string) error {
	if s.modernSession() {
		return s.writeListChanged()
	}
	message := map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/message",
		"params": map[string]any{
			"level":  "warning",
			"logger": "gortex",
			"data": map[string]any{
				"code":                     "gortex_session_reset",
				"message":                  "Gortex daemon restarted; daemon-owned MCP session state was reset and protocol initialization was restored. Re-orient before continuing.",
				"previous_daemon_instance": previous,
				"daemon_instance":          current,
				"logical_session_id":       s.handshake.LogicalSessionID,
			},
		},
	}
	frame, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if err := s.writeHost(append(frame, '\n')); err != nil {
		return err
	}
	return s.writeHost([]byte(proxyToolsListChangedFrame))
}

// writeSessionReset answers a request the proxy did not forward because the
// daemon restarted. lost names the session state the restart lost, for the
// write fence.
func (s *proxyRelayState) writeSessionReset(id json.RawMessage, lost []string) error {
	message := "Gortex daemon restarted and daemon-owned MCP session state was reset. The request was not executed; re-orient and retry."
	data := map[string]any{
		"retryable":       true,
		"session_reset":   true,
		"required_action": "reorient_then_retry",
	}
	if len(lost) > 0 {
		message = "Gortex daemon restarted and session state was lost (" + strings.Join(lost, ", ") +
			"). The request was not executed; re-orient, then retry."
		data["lost"] = lost
	}
	reply, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    proxySessionResetCode,
			"message": message,
			"data":    data,
		},
	})
	if err != nil {
		return err
	}
	return s.writeHost(append(reply, '\n'))
}

// openListen records the host's subscriptions/listen. With a daemon
// connected it is forwarded and the daemon acknowledges it. Without one the
// proxy acknowledges it with the filter the daemon's capabilities allow, and
// the dialer opens it on the daemon at the next connect. In the mismatch
// sub-state it is answered with the mismatch error. handled is false for a
// listen without a usable id, which takes the ordinary request path.
func (s *proxyRelayState) openListen(frame []byte, parsed proxyHostFrame) (handled bool, err error) {
	if !parsed.idOK {
		return false, nil
	}
	id, key := parsed.id, parsed.idKey
	s.modern = true
	if s.client == nil && s.mismatch != nil {
		return true, s.writeMismatch(id, false)
	}
	s.listen = append([]byte(nil), frame...)
	s.listenID, s.listenKey = id, key
	s.listenFilter = mcpgo.SubscriptionFilter{}
	s.listenAcked = false
	s.stateGen++
	if s.client != nil {
		if _, err := s.writeDaemon(frame); err != nil {
			// The dialer re-opens the listen; the host has no
			// acknowledgement yet, so the daemon's is forwarded then.
			return true, s.lose(err)
		}
		return true, nil
	}
	allowed := gortexmcp.ColdStartSubscriptions(proxyFrameSubscriptionFilter(frame))
	if err := s.writeListenAck(id, allowed); err != nil {
		return true, err
	}
	if allowed.IsEmpty() {
		// Nothing to deliver: the stream ends at once, as on the daemon.
		s.clearListen()
		return true, s.writeListenClosed(id)
	}
	s.listenAcked = true
	s.listenFilter = allowed
	s.requestConnect()
	return true, nil
}

// noteListenCancel clears the open listen when the host cancels it, with or
// without a daemon, so a cancelled stream is never re-opened.
func (s *proxyRelayState) noteListenCancel(parsed proxyHostFrame) {
	if s.listen == nil || parsed.method != "notifications/cancelled" {
		return
	}
	if key, ok := canonicalJSONRPCID(parsed.cancelRequestID); ok && key == s.listenKey {
		s.clearListen()
	}
}

// clearListen forgets the open listen. A waiting dialer gets the new state
// before its next attempt, and a restore already under way for the old state
// is discarded by its generation. In the mismatch sub-state the dialer keeps
// its slower re-check.
func (s *proxyRelayState) clearListen() {
	s.listen, s.listenID, s.listenKey = nil, nil, ""
	s.listenFilter = mcpgo.SubscriptionFilter{}
	s.listenAcked = false
	s.stateGen++
	if s.client == nil && s.mismatch == nil {
		s.requestConnect()
	}
}

// applyListenReopen settles the listen the dialer re-opened. A rejection or
// close ends the host's stream with the daemon's response. An
// acknowledgement updates the established filter and reaches the host only
// when the host has none yet.
func (s *proxyRelayState) applyListenReopen(result proxyDialResult) error {
	if s.listen == nil {
		return nil
	}
	switch {
	case result.listenEnded != nil:
		s.clearListen()
		return s.writeHost(result.listenEnded)
	case result.listenAck != nil:
		established := proxyFrameSubscriptionFilter(result.listenAck)
		if s.listenAcked && proxyFilterNarrower(established, s.listenFilter) && !s.listenNarrowLogged && s.stderr != nil {
			s.listenNarrowLogged = true
			fmt.Fprintln(s.stderr, "[gortex mcp] the daemon re-opened subscriptions/listen with fewer notification types than the host was acknowledged")
		}
		s.listenFilter = established
		if s.listenAcked {
			return nil
		}
		s.listenAcked = true
		return s.writeHost(result.listenAck)
	}
	return nil
}

// writeListChanged tells the host to read tools/list again. An
// initialize-era host always gets it. A 2026-07-28 host gets it only when
// its open listen opted in, tagged with the listen's subscription id.
func (s *proxyRelayState) writeListChanged() error {
	if !s.modernSession() {
		return s.writeHost([]byte(proxyToolsListChangedFrame))
	}
	if s.listen == nil || !s.listenFilter.ToolsListChanged {
		return nil
	}
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/tools/list_changed",
		"params": map[string]any{
			"_meta": map[string]json.RawMessage{mcpgo.MetaKeySubscriptionID: s.listenID},
		},
	})
	if err != nil {
		return err
	}
	return s.writeHost(append(frame, '\n'))
}

// writeListenAck acknowledges a listen the way the daemon does: the
// established filter, tagged with the listen's id.
func (s *proxyRelayState) writeListenAck(id json.RawMessage, filter mcpgo.SubscriptionFilter) error {
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/subscriptions/acknowledged",
		"params": map[string]any{
			"_meta":         map[string]json.RawMessage{mcpgo.MetaKeySubscriptionID: id},
			"notifications": filter,
		},
	})
	if err != nil {
		return err
	}
	return s.writeHost(append(frame, '\n'))
}

// writeListenClosed ends a listen stream with the result the daemon sends,
// including the result type and server identity the daemon's MCP layer
// stamps on every 2026-07-28 result.
func (s *proxyRelayState) writeListenClosed(id json.RawMessage) error {
	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result": map[string]any{
			"_meta": map[string]any{
				mcpgo.MetaKeySubscriptionID: id,
				mcpgo.MetaKeyServerInfo:     map[string]string{"name": "gortex", "version": gortexmcp.Version},
			},
			"resultType": mcpgo.ResultTypeComplete,
		},
	})
	if err != nil {
		return err
	}
	return s.writeHost(append(frame, '\n'))
}

// outageCause is the error that describes the current outage.
func (s *proxyRelayState) outageCause() error {
	if s.lastErr != nil {
		return s.lastErr
	}
	return daemon.ErrDaemonUnavailable
}

// daemonState classifies the outage for -32098 replies: no attempt has
// failed yet (starting), nothing listens on the socket or the daemon closed
// the connection (stopped), or the daemon is there but not usable
// (unreachable).
func (s *proxyRelayState) daemonState() string {
	switch {
	case s.startNeeded:
		return "stopped"
	case s.lastErr == nil:
		return "starting"
	case errors.Is(s.lastErr, daemon.ErrDaemonUnavailable), proxyPeerClosed(s.lastErr):
		return "stopped"
	default:
		return "unreachable"
	}
}

// proxyPeerClosed reports whether a connection error means the daemon closed
// its end, as a daemon that exits does.
func proxyPeerClosed(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

func (s *proxyRelayState) writeUnavailable(id json.RawMessage, cause error, retryable, deliveryUnknown bool) error {
	message := "Gortex daemon is unavailable; the MCP transport remains active."
	if deliveryUnknown && !retryable {
		message += " Request delivery is unknown; do not retry automatically. Inspect mutation state first."
	} else if retryable {
		message += " Retry after the daemon recovers."
	}
	data := map[string]any{
		"retryable":        retryable,
		"delivery_unknown": deliveryUnknown,
		"daemon_state":     s.daemonState(),
	}
	if s.startNeeded {
		command := s.startCommand
		if command == "" {
			command = "gortex daemon start"
		}
		message += " No daemon will start by itself; start it with `" + command + "`."
		data["required_action"] = "start_daemon"
	}
	if cause != nil {
		data["cause"] = cause.Error()
	}
	reply, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    proxyDaemonUnavailableCode,
			"message": message,
			"data":    data,
		},
	})
	if err != nil {
		return err
	}
	return s.writeHost(append(reply, '\n'))
}

// enterMismatch switches to the mismatch sub-state: one stderr line on entry,
// and parked reads are answered now rather than when the hold expires, since
// waiting cannot help them.
func (s *proxyRelayState) enterMismatch(identity daemonIdentity) error {
	entering := s.mismatch == nil
	s.mismatch = &identity
	if !entering {
		return nil
	}
	s.recordEvent(proxyEventMismatch, "version_mismatch", daemonVersionLabel(identity.version))
	if s.stderr != nil {
		fmt.Fprintf(s.stderr, "[gortex mcp] daemon %s (protocol %s) is incompatible with this binary %s (protocol %d); %s\n",
			daemonVersionLabel(identity.version), identity.protocolLabel(), daemonVersionLabel(binaryVersion()),
			daemon.ProtocolVersion, proxyMismatchRemedy(proxyMismatchAction(identity, binaryVersion())))
	}
	for _, pending := range s.parked() {
		delete(s.pending, pending.key)
		s.rearmNote(pending)
		if err := s.writeMismatch(pending.id, true); err != nil {
			return err
		}
	}
	s.armParkTimer()
	if s.listen != nil {
		// No compatible daemon will re-open the listen: end the stream.
		id := s.listenID
		s.clearListen()
		if err := s.writeMismatch(id, false); err != nil {
			return err
		}
	}
	return nil
}

// recordEvent writes one episode to the event log, with the session's client
// and the current or last daemon. daemonVersion overrides the connected
// daemon's version, for an incompatible daemon the relay never connected to.
func (s *proxyRelayState) recordEvent(kind, cause, daemonVersion string) {
	if s.eventLog == nil {
		return
	}
	event := proxyEvent{
		At:             time.Now().UTC(),
		Event:          kind,
		Cause:          cause,
		PID:            s.handshake.PID,
		ProxyVersion:   daemonVersionLabel(binaryVersion()),
		DaemonVersion:  daemonVersion,
		DaemonInstance: s.daemonInstance,
		Generation:     s.connGen,
	}
	event.ClientName, event.ClientVersion = proxyEventClientInfo(s.initialize)
	if event.DaemonVersion == "" && s.client != nil {
		event.DaemonVersion = s.client.Ack.DaemonVersion
	}
	s.eventLog.record(event)
}

// applyEnsure takes the outcome of the startup daemon check, and the first
// connect attempt starts now. That attempt, not the check, decides whether
// the daemon is incompatible.
func (s *proxyRelayState) applyEnsure(outcome proxyEnsureOutcome) {
	s.ensurePending = false
	s.applyEnsureOutcome(outcome)
	s.armEnsureRetry(s.timings.ensureEvery)
	s.requestConnect()
}

// applyEnsureOutcome records whether the host must start the daemon, and a
// failed start once per outage.
func (s *proxyRelayState) applyEnsureOutcome(outcome proxyEnsureOutcome) {
	s.startNeeded = outcome.startNeeded
	s.startCommand = outcome.startCommand
	if outcome.failure != "" && !s.ensureFailedLogged {
		s.ensureFailedLogged = true
		s.recordEvent(proxyEventEnsureFailed, outcome.failure, "")
	}
}

// startEnsure runs a daemon check off the relay loop and delivers its
// outcome on done, which must have room for it.
func (s *proxyRelayState) startEnsure(done chan<- proxyEnsureOutcome, check func() proxyEnsureOutcome) {
	s.ensureJobs.Add(1)
	go func() {
		defer s.ensureJobs.Done()
		done <- check()
	}()
}

// joinEnsure waits, up to timings.ensureExitWait, for the daemon checks
// still running. A check can be in the middle of a stale-daemon handoff;
// leaving then could stop the old daemon without starting the new one.
func (s *proxyRelayState) joinEnsure() {
	if s.timings.ensureExitWait <= 0 {
		return
	}
	joined := make(chan struct{})
	go func() {
		s.ensureJobs.Wait()
		close(joined)
	}()
	timer := time.NewTimer(s.timings.ensureExitWait)
	defer timer.Stop()
	select {
	case <-joined:
	case <-timer.C:
	}
}

// armEnsureRetry schedules the next daemon check, after wait, when the
// session re-runs it and none is scheduled or running.
func (s *proxyRelayState) armEnsureRetry(wait time.Duration) {
	if s.ensureRetry == nil || wait <= 0 || s.ensureTimer != nil || s.ensureRetryDone != nil {
		return
	}
	s.ensureTimer = time.NewTimer(wait)
}

// runEnsureRetry runs the daemon check off the relay loop while no daemon
// is connected. In the mismatch state it is skipped while the incompatible
// daemon is still reachable, since the check must not replace a daemon
// another host may be relying on, and when that daemon is newer, since only
// a newer MCP host helps then. Once an older incompatible daemon is gone the
// check runs, and starts this binary's daemon where autostart allows.
func (s *proxyRelayState) runEnsureRetry() {
	if s.client != nil || s.ensurePending {
		return
	}
	if s.mismatch != nil && (s.mismatchReachable || proxyMismatchAction(*s.mismatch, binaryVersion()) == "restart_mcp_host") {
		s.armEnsureRetry(s.ensureWait(s.timings.ensureEvery))
		return
	}
	s.ensureRan = true
	done := make(chan proxyEnsureOutcome, 1)
	s.ensureRetryDone = done
	s.startEnsure(done, s.ensureRetry)
}

// applyEnsureRetry takes the outcome of a re-run daemon check. A daemon
// that connected meanwhile makes it moot. Otherwise it updates whether the
// host must start the daemon, cuts the dialer's backoff short so a daemon
// the check just started is picked up at once, and schedules the next check.
func (s *proxyRelayState) applyEnsureRetry(outcome proxyEnsureOutcome) {
	if s.client != nil {
		return
	}
	s.applyEnsureOutcome(outcome)
	s.lastKick = time.Time{}
	s.kickDialer()
	s.armEnsureRetry(s.ensureWait(s.timings.ensureEvery))
}

// ensureWait is the wait before the next daemon check: base, or the longer
// wait backOffEnsure set.
func (s *proxyRelayState) ensureWait(base time.Duration) time.Duration {
	return max(base, s.ensureDelay)
}

// backOffEnsure sets the wait before the next daemon check when a
// connection that lasted lived is lost. A new daemon reached after a re-run
// and lost within timings.ensureStable doubles it, up to timings.ensureMax,
// and records an ensure_failed event, so a daemon that starts and then dies
// is not started again every ensureEvery. A connection that lasted longer
// resets it.
func (s *proxyRelayState) backOffEnsure(lived time.Duration) {
	watched := s.connWatched
	s.connWatched = false
	if lived >= s.timings.ensureStable {
		s.ensureDelay = 0
		return
	}
	if !watched {
		return
	}
	s.ensureDelay = min(2*s.ensureWait(s.timings.ensureEvery), s.timings.ensureMax)
	s.recordEvent(proxyEventEnsureFailed, proxyEnsureCauseExitedAfterStart, "")
	if s.stderr != nil {
		fmt.Fprintf(s.stderr, "[gortex mcp] daemon was lost within %s of starting; next autostart check in %s\n", s.timings.ensureStable, s.ensureWait(s.timings.ensureAfter))
	}
}

// writeMismatch answers a request while the daemon is incompatible: -32098,
// not retryable, with the versions on both sides and the action that fixes
// it.
func (s *proxyRelayState) writeMismatch(id json.RawMessage, deliveryUnknown bool) error {
	identity := *s.mismatch
	local := binaryVersion()
	action := proxyMismatchAction(identity, local)
	var daemonProtocol any
	if identity.protocolKnown {
		daemonProtocol = identity.protocol
	}
	data := map[string]any{
		"retryable":        false,
		"delivery_unknown": deliveryUnknown,
		"cause":            "version_mismatch",
		"daemon_state":     "incompatible",
		"required_action":  action,
		"daemon_version":   daemonVersionLabel(identity.version),
		"daemon_protocol":  daemonProtocol,
		"proxy_version":    daemonVersionLabel(local),
		"proxy_protocol":   daemon.ProtocolVersion,
	}
	message := fmt.Sprintf("Gortex daemon %s (protocol %s) is incompatible with this MCP server %s (protocol %d); %s.",
		daemonVersionLabel(identity.version), identity.protocolLabel(), daemonVersionLabel(local),
		daemon.ProtocolVersion, proxyMismatchRemedy(action))
	reply, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    proxyDaemonUnavailableCode,
			"message": message,
			"data":    data,
		},
	})
	if err != nil {
		return err
	}
	return s.writeHost(append(reply, '\n'))
}

// proxyMismatchAction decides which side of a mismatch must change. The
// protocol number decides first; the release decides only when the protocol
// is unknown or equal. A newer daemon means this proxy is the stale side, so
// the host must restart it from the upgraded binary; otherwise the daemon
// must be restarted.
func proxyMismatchAction(identity daemonIdentity, local string) string {
	if identity.protocolKnown && identity.protocol != daemon.ProtocolVersion {
		if identity.protocol > daemon.ProtocolVersion {
			return "restart_mcp_host"
		}
		return "restart_daemon"
	}
	if identity.version == "" || identity.version == "v0.0.0-dev" || local == "" || local == "v0.0.0-dev" {
		// A development build has no release order.
		return "restart_daemon"
	}
	if daemonRelease, err := semver.Parse(identity.version); err == nil {
		if localRelease, err := semver.Parse(local); err == nil && semver.Compare(daemonRelease, localRelease) > 0 {
			return "restart_mcp_host"
		}
	}
	return "restart_daemon"
}

func proxyMismatchRemedy(action string) string {
	if action == "restart_mcp_host" {
		return "restart the MCP host so it starts the upgraded gortex binary"
	}
	return "run `gortex daemon restart`"
}

// proxySessionStateTool reports whether a successful call to the tool leaves
// daemon-held session state that a new daemon instance cannot get back. name
// is the call's effect tool, so a facade call is judged by the legacy tool
// its operation runs (session with operation subscribe is
// subscribe_diagnostics, overlay with push is overlay_push). The daemon's
// effect registry decides. The proxy replays planning mode itself, and the
// host re-derives tools_search promotions and subscriptions from the
// tools/list_changed it is sent, so those are not counted.
func proxySessionStateTool(name string) bool {
	if !daemon.HasEffect(name, daemon.EffectSessionWrite) {
		return false
	}
	switch {
	case name == "tools_search", strings.HasPrefix(name, "subscribe_"), strings.HasPrefix(name, "unsubscribe_"):
		return false
	}
	return true
}

// appendProxyResetNote adds note as a text content item to a tools/call
// result. ok is false when the response has no result object.
func appendProxyResetNote(response []byte, note string) ([]byte, bool) {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(response, &envelope) != nil {
		return nil, false
	}
	rawResult, found := envelope["result"]
	if !found {
		return nil, false
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(rawResult, &result) != nil || result == nil {
		return nil, false
	}
	var content []json.RawMessage
	if rawContent, has := result["content"]; has {
		if json.Unmarshal(rawContent, &content) != nil {
			return nil, false
		}
	}
	item, err := json.Marshal(map[string]string{"type": "text", "text": note})
	if err != nil {
		return nil, false
	}
	rawContent, err := json.Marshal(append(content, item))
	if err != nil {
		return nil, false
	}
	result["content"] = rawContent
	if rawResult, err = json.Marshal(result); err != nil {
		return nil, false
	}
	envelope["result"] = rawResult
	out, err := json.Marshal(envelope)
	if err != nil {
		return nil, false
	}
	return append(out, '\n'), true
}

// proxyPlanningToggleEditing reports whether a planning-mode toggle switches
// to editing mode. The mode is read where the daemon reads it: the call's
// mode argument, or for the session facade the nested arguments object.
func proxyPlanningToggleEditing(frame []byte) bool {
	var envelope struct {
		Params struct {
			Arguments struct {
				Mode      string `json:"mode"`
				Arguments struct {
					Mode string `json:"mode"`
				} `json:"arguments"`
			} `json:"arguments"`
		} `json:"params"`
	}
	// A field of an unexpected type is left empty; an unknown mode keeps the
	// toggle, which the daemon then judges.
	_ = json.Unmarshal(frame, &envelope)
	mode := envelope.Params.Arguments.Mode
	if mode == "" {
		mode = envelope.Params.Arguments.Arguments.Mode
	}
	planning, known := gortexmcp.ParsePlanningMode(mode)
	return known && !planning
}

// proxyRequestID returns a request's id and the id's canonical key.
func proxyRequestID(frame []byte) (json.RawMessage, string, bool) {
	var envelope struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(frame, &envelope) != nil || missingJSONRPCID(envelope.ID) {
		return nil, "", false
	}
	key, ok := canonicalJSONRPCID(envelope.ID)
	if !ok {
		return nil, "", false
	}
	return append(json.RawMessage(nil), envelope.ID...), key, true
}

func proxyRequestIDKey(frame []byte) (string, bool) {
	_, key, ok := proxyRequestID(frame)
	return key, ok
}

// proxyListenAckKey returns the canonical key of the subscription id a
// notifications/subscriptions/acknowledged frame is tagged with.
func proxyListenAckKey(frame []byte) (string, bool) {
	var envelope struct {
		Method string `json:"method"`
		Params struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if json.Unmarshal(frame, &envelope) != nil || envelope.Method != "notifications/subscriptions/acknowledged" {
		return "", false
	}
	raw, has := envelope.Params.Meta[mcpgo.MetaKeySubscriptionID]
	if !has {
		return "", false
	}
	return canonicalJSONRPCID(raw)
}

// proxyFrameSubscriptionFilter returns params.notifications of a
// subscriptions/listen request or of its acknowledgement.
func proxyFrameSubscriptionFilter(frame []byte) mcpgo.SubscriptionFilter {
	var envelope struct {
		Params struct {
			Notifications mcpgo.SubscriptionFilter `json:"notifications"`
		} `json:"params"`
	}
	_ = json.Unmarshal(frame, &envelope)
	return envelope.Params.Notifications
}

// proxyUnsolicitedNotification reports whether a daemon frame is a change
// notification without a subscription id. During a restore the daemon does
// not know yet that the session is on 2026-07-28 and broadcasts such
// notifications; a 2026-07-28 host never opted in to them.
func proxyUnsolicitedNotification(frame []byte) bool {
	var envelope struct {
		Method string `json:"method"`
		Params struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if json.Unmarshal(frame, &envelope) != nil {
		return false
	}
	switch envelope.Method {
	case "notifications/tools/list_changed", "notifications/prompts/list_changed",
		"notifications/resources/list_changed", "notifications/resources/updated":
		_, tagged := envelope.Params.Meta[mcpgo.MetaKeySubscriptionID]
		return !tagged
	}
	return false
}

// proxyFilterNarrower reports whether established lacks a notification type
// that previous had.
func proxyFilterNarrower(established, previous mcpgo.SubscriptionFilter) bool {
	if (previous.ToolsListChanged && !established.ToolsListChanged) ||
		(previous.PromptsListChanged && !established.PromptsListChanged) ||
		(previous.ResourcesListChanged && !established.ResourcesListChanged) {
		return true
	}
	kept := make(map[string]bool, len(established.ResourceSubscriptions))
	for _, uri := range established.ResourceSubscriptions {
		kept[uri] = true
	}
	for _, uri := range previous.ResourceSubscriptions {
		if !kept[uri] {
			return true
		}
	}
	return false
}

// proxyListenAckMethod lets the relay skip parsing a daemon frame that
// cannot be a listen acknowledgement.
var proxyListenAckMethod = []byte("notifications/subscriptions/acknowledged")

// proxyHostEnvelope holds every field the relay reads from a host frame, so
// a frame is parsed once. Its _meta field tag must equal
// mcpgo.MetaKeyProtocolVersion (TestProxyHostEnvelopeProtocolVersionTag).
type proxyHostEnvelope struct {
	Method string          `json:"method"`
	ID     json.RawMessage `json:"id"`
	Params struct {
		Name      string `json:"name"`
		Arguments struct {
			Operation string `json:"operation"`
		} `json:"arguments"`
		Meta struct {
			ProtocolVersion string `json:"io.modelcontextprotocol/protocolVersion"`
		} `json:"_meta"`
		// RequestID is the id a notifications/cancelled names.
		RequestID json.RawMessage `json:"requestId"`
	} `json:"params"`
}

// proxyHostFrame is the parsed form of one host frame.
type proxyHostFrame struct {
	method string
	// id and idKey are the request id and its canonical key; idOK is false
	// when the frame has no usable id.
	id    json.RawMessage
	idKey string
	idOK  bool
	// tool and operation are set for tools/call.
	tool      string
	operation string
	// protocolVersion is the 2026-07-28 _meta protocol version, if named.
	protocolVersion string
	cancelRequestID json.RawMessage
}

// parseProxyHostFrame parses a host frame once. A field of an unexpected JSON
// type is left empty and the rest of the frame still counts, as before this
// parse was shared; a frame that is not JSON yields the zero value.
func parseProxyHostFrame(frame []byte) proxyHostFrame {
	var envelope proxyHostEnvelope
	if err := json.Unmarshal(frame, &envelope); err != nil {
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) {
			return proxyHostFrame{}
		}
	}
	parsed := proxyHostFrame{
		method:          envelope.Method,
		protocolVersion: envelope.Params.Meta.ProtocolVersion,
		cancelRequestID: envelope.Params.RequestID,
	}
	if !missingJSONRPCID(envelope.ID) {
		if key, ok := canonicalJSONRPCID(envelope.ID); ok {
			parsed.id, parsed.idKey, parsed.idOK = envelope.ID, key, true
		}
	}
	if envelope.Method == "tools/call" {
		parsed.tool = envelope.Params.Name
		parsed.operation = envelope.Params.Arguments.Operation
	}
	return parsed
}

// pending returns the request to track for a reply, or false for a
// notification, a reply to a daemon request, or a frame without a usable id.
func (p proxyHostFrame) pending(frame []byte) (*proxyPendingRequest, bool) {
	if p.method == "" || !p.idOK {
		return nil, false
	}
	effectTool := p.effectTool()
	return &proxyPendingRequest{
		id:             p.id,
		key:            p.idKey,
		frame:          append([]byte(nil), frame...),
		idempotent:     p.retryable(),
		tool:           p.tool,
		effectTool:     effectTool,
		planningToggle: effectTool == "set_planning_mode",
	}, true
}

// effectTool returns the tool whose effect a tools/call has. A facade call
// with an effect is resolved through the facade table to the legacy tool its
// operation runs; read-only tools and other names are their own effect tool.
func (p proxyHostFrame) effectTool() string {
	if p.tool == "" || !daemon.IsEffectful(p.tool) {
		return p.tool
	}
	return gortexmcp.LegacyToolForFacadeOperation(p.tool, p.operation)
}

// retryable reports whether a reconnect may re-send the request.
func (p proxyHostFrame) retryable() bool {
	// The daemon can deduplicate a replay only when it admitted the exact raw ID
	// to its bounded response cache. Keep proxy replay admission identical.
	if len(bytes.TrimSpace(p.id)) > daemon.MCPResponseCacheMaxIDBytes {
		return false
	}
	switch p.method {
	case "initialize", "server/discover", "ping", "tools/list", "resources/list", "resources/templates/list", "prompts/list":
		return true
	case "tools/call":
		return proxyReplayableTools[p.tool]
	}
	return false
}

func pendingRequest(frame []byte) (*proxyPendingRequest, bool) {
	return parseProxyHostFrame(frame).pending(frame)
}

func retryableProxyRequest(frame []byte) bool {
	return parseProxyHostFrame(frame).retryable()
}

func responseIDKey(frame []byte) (string, bool) {
	var envelope struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
	}
	if json.Unmarshal(frame, &envelope) != nil || envelope.Method != "" || missingJSONRPCID(envelope.ID) {
		return "", false
	}
	return canonicalJSONRPCID(envelope.ID)
}

func missingJSONRPCID(id json.RawMessage) bool {
	// RawMessage is nil only when the object field was absent. Explicit null
	// has non-zero raw bytes and is a request ID that must be echoed verbatim.
	return len(id) == 0
}

func canonicalJSONRPCID(id json.RawMessage) (string, bool) {
	raw := bytes.TrimSpace(id)
	if len(raw) == 0 || !json.Valid(raw) {
		return "", false
	}
	if bytes.Equal(raw, []byte("null")) {
		return "null", true
	}
	if raw[0] == '"' {
		// Canonicalize string escapes while keeping string and numeric ID
		// namespaces disjoint ("1" must never correlate with 1).
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return "", false
		}
		canonical, err := json.Marshal(value)
		if err != nil {
			return "", false
		}
		return "s:" + string(canonical), true
	}

	// Decode with UseNumber so integers above 2^53 retain every digit. Using
	// interface{} + json.Unmarshal here would round through float64 and could
	// collapse adjacent request IDs into one pending-map entry.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return "", false
	}
	number, ok := value.(json.Number)
	if !ok {
		return "", false
	}
	return "n:" + number.String(), true
}

// proxyReplayableTools are the tools a reconnect may re-send while a call is
// in flight. Each must be read-only in the daemon's effect registry
// (TestReplayableToolsAreReadOnlyInEffectRegistry). analyze is left out: the
// registry exempts the legacy tool by name, but some of its kinds run durable
// graph enrichers.
var proxyReplayableTools = map[string]bool{
	"capabilities": true,
	"explore":      true,
	"search":       true,
	"read":         true,
	"relations":    true,
	"trace":        true,
	"workspace":    true,
	"recall":       true,
}

func streamProxyFrames(ctx context.Context, src io.Reader) <-chan proxyFrameEvent {
	out := make(chan proxyFrameEvent, 16)
	go func() {
		defer close(out)
		reader := bufio.NewReaderSize(src, 1<<20)
		for {
			frame, err := reader.ReadBytes('\n')
			if len(frame) > 0 {
				select {
				case out <- proxyFrameEvent{frame: frame}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					select {
					case out <- proxyFrameEvent{err: err}:
					case <-ctx.Done():
					}
				} else if src != nil {
					select {
					case out <- proxyFrameEvent{err: io.EOF}:
					case <-ctx.Done():
					}
				}
				return
			}
		}
	}()
	return out
}

// readProxyDaemonFrames reads one daemon connection through the Client's own
// buffered reader. The handshake and the protocol restore read through that
// reader too, so a frame the daemon sent in the same socket write as the
// handshake ack or the restore response is already buffered there; reading
// the raw connection would lose it. Events carry gen, the connection's
// generation. ctx belongs to the connection, so the reader never blocks once
// the connection is replaced.
func readProxyDaemonFrames(ctx context.Context, client *daemon.Client, gen uint64, out chan<- proxyDaemonEvent) {
	for {
		frame, err := client.ReadMCPFrame()
		select {
		case out <- proxyDaemonEvent{gen: gen, frame: frame, err: err}:
		case <-ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

func writeProxyFrame(dst io.Writer, frame []byte) (int, error) {
	written := 0
	for len(frame) > 0 {
		n, err := dst.Write(frame)
		written += n
		frame = frame[n:]
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

func logProxyConnection(stderr io.Writer, client *daemon.Client, reconnected bool) {
	if stderr == nil || client == nil {
		return
	}
	verb := "proxying"
	if reconnected {
		verb = "reconnected"
	}
	if client.Ack.Warming {
		fmt.Fprintf(stderr,
			"[gortex mcp] %s to daemon (session %s, daemon warming up — phase %q; graph still filling)\n",
			verb, client.Ack.SessionID, client.Ack.WarmupPhase)
		return
	}
	fmt.Fprintf(stderr, "[gortex mcp] %s to daemon (session %s, default_repo=%q)\n",
		verb, client.Ack.SessionID, client.Ack.DefaultRepo)
}
