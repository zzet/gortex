package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

// Timings of the stdio proxy's reconnect logic, one named constant each. The
// relay and the dialer read them through proxyTimings, so tests pass their own
// values instead of changing package state.
const (
	// proxyStartupHold is how long a host frame that arrives before the
	// first connect attempt resolves waits for it. A frame still held then
	// is answered as if the daemon were unavailable.
	proxyStartupHold = 500 * time.Millisecond
	// proxyReplayHold is how long an in-flight replayable read waits for the
	// next handoff after the daemon connection drops. It also bounds the
	// protocol restore on a new connection.
	proxyReplayHold = 5 * time.Second
	// proxyWriteDeadline bounds each chunk written to the daemon socket
	// (see proxyWriteChunk). A daemon that takes nothing for this long
	// counts as a lost connection.
	proxyWriteDeadline = 5 * time.Second
	// proxyBackoffMin and proxyBackoffMax bound the dialer's delay between
	// attempts. The delay doubles from the minimum to the maximum, and the
	// dialer never gives up.
	proxyBackoffMin = 250 * time.Millisecond
	proxyBackoffMax = time.Second
	// proxyMismatchRetry is how often the dialer re-checks a daemon that
	// speaks an incompatible protocol.
	proxyMismatchRetry = 30 * time.Second
	// proxyResetCoalesce is the shortest gap between two sets of restart
	// notifications. A trailing set always follows the last restart.
	proxyResetCoalesce = 2 * time.Second
	// proxyDropLogInterval limits the stderr line for host notifications
	// dropped while the daemon is unavailable to one per kind per interval.
	proxyDropLogInterval = 60 * time.Second
	// proxyEnsureRetryAfter is how long a lost daemon connection stays lost
	// before the proxy runs the autostart check itself, so a daemon that
	// crashed is started again; proxyEnsureRetry is how often it re-runs the
	// check while no daemon connects. The check never starts a daemon the
	// user stopped, one a service unit owns, or one whose last start failed
	// within the spawn cooldown.
	proxyEnsureRetryAfter = 10 * time.Second
	proxyEnsureRetry      = 10 * time.Second
	// proxyEnsureStable is how long a daemon that came up after a re-run
	// must stay connected. One lost sooner doubles the wait before the next
	// check, up to proxyEnsureRetryMax, so a daemon that starts and then
	// dies is not started again every 10 s; a connection that lasts longer
	// resets the wait.
	proxyEnsureStable   = 30 * time.Second
	proxyEnsureRetryMax = 5 * time.Minute
	// proxyEnsureExitWait is how long the proxy, once its host has gone,
	// waits for a daemon check still running, so a stale-daemon handoff is
	// not cut off between stopping the old daemon and starting the new one.
	proxyEnsureExitWait = 10 * time.Second
)

// proxyStartupQueueMax bounds the frames held during the startup hold. A
// frame beyond it ends the hold early, so order is kept.
const proxyStartupQueueMax = 256

type proxyTimings struct {
	startupHold     time.Duration
	replayHold      time.Duration
	writeDeadline   time.Duration
	backoffMin      time.Duration
	backoffMax      time.Duration
	mismatchRetry   time.Duration
	resetCoalesce   time.Duration
	dropLogInterval time.Duration
	ensureAfter     time.Duration
	ensureEvery     time.Duration
	ensureStable    time.Duration
	ensureMax       time.Duration
	ensureExitWait  time.Duration
}

func defaultProxyTimings() proxyTimings {
	return proxyTimings{
		startupHold:     proxyStartupHold,
		replayHold:      proxyReplayHold,
		writeDeadline:   proxyWriteDeadline,
		backoffMin:      proxyBackoffMin,
		backoffMax:      proxyBackoffMax,
		mismatchRetry:   proxyMismatchRetry,
		resetCoalesce:   proxyResetCoalesce,
		dropLogInterval: proxyDropLogInterval,
		ensureAfter:     proxyEnsureRetryAfter,
		ensureEvery:     proxyEnsureRetry,
		ensureStable:    proxyEnsureStable,
		ensureMax:       proxyEnsureRetryMax,
		ensureExitWait:  proxyEnsureExitWait,
	}
}

// proxySessionTimings are the timings of a `gortex mcp` session; tests
// shorten them.
var proxySessionTimings = defaultProxyTimings

// nextProxyBackoff returns the delay after a failed attempt that followed a
// delay of current: the minimum first, then doubling up to the maximum.
func nextProxyBackoff(current time.Duration, timings proxyTimings) time.Duration {
	if current < timings.backoffMin {
		return timings.backoffMin
	}
	next := current * 2
	if next > timings.backoffMax {
		next = timings.backoffMax
	}
	return next
}

// proxyEnsureOutcome is what the daemon check found, for a session that
// relays while no daemon is connected. Whether a daemon is incompatible is
// left to the connect attempt that follows.
type proxyEnsureOutcome struct {
	// startNeeded is set when no daemon runs and none will be started for
	// this session: autostart is off, or the user stopped the daemon.
	// startCommand is then the command that starts it.
	startNeeded  bool
	startCommand string
	// failure names why a start the check tried left no daemon (an
	// ensureCause constant), or is empty.
	failure string
}

// proxyRestoreSnapshot is the host protocol state a new daemon instance must
// be given before the relay may use the connection.
type proxyRestoreSnapshot struct {
	// stateGen is the relay's protocol-state generation the snapshot was
	// taken at. A result for an older generation is discarded.
	stateGen    uint64
	initialize  []byte
	initialized []byte
	// planning is the host's last successful planning-mode toggle.
	planning []byte
	// listen is the host's open subscriptions/listen request. The daemon
	// drops a listen with its socket, so every connect re-opens it under the
	// host's own id.
	listen []byte
	// previousInstance is the daemon instance the session last used; a
	// connection to the same instance keeps the daemon-side session.
	previousInstance string
}

// proxyDialResult is what the dialer hands the relay: a restored client, or
// the error of a failed attempt.
type proxyDialResult struct {
	stateGen uint64
	client   *daemon.Client
	// preserved means the daemon kept the logical session (same instance),
	// so nothing was restored.
	preserved bool
	// prelude holds daemon frames that arrived during the restore, in order.
	prelude          [][]byte
	planningRestored bool
	// listenAck is the daemon's acknowledgement of the re-opened listen;
	// listenEnded is its response to the listen when it rejected or closed
	// it instead.
	listenAck   []byte
	listenEnded []byte
	err         error
}

// proxyDialer owns dialing and protocol restore, off the relay goroutine. The
// relay asks for a connection on want, nudges a waiting dialer on kick, and
// receives restored clients and attempt errors on results.
//
// The handover of a restored client is synchronous: after sending one, the
// dialer waits for the relay's verdict on verdicts before it reads want
// again. The relay installs the client and tells the dialer to stop
// (stopDialing), or closes it and tells it to dial again for the newest
// snapshot (dialAgain). So the dialer never dials while a client is pending or
// installed, and a snapshot queued twice for one state change costs one dial.
type proxyDialer struct {
	handshake daemon.Handshake
	dial      func(daemon.Handshake) (*daemon.Client, error)
	timings   proxyTimings
	// idSuffix makes restore request ids unique to this process, so they
	// never collide with an id the host chose.
	idSuffix string

	want     chan proxyRestoreSnapshot
	kick     chan struct{}
	results  chan proxyDialResult
	verdicts chan bool
}

func newProxyDialer(h daemon.Handshake, dial func(daemon.Handshake) (*daemon.Client, error), timings proxyTimings) *proxyDialer {
	return &proxyDialer{
		handshake: h,
		dial:      dial,
		timings:   timings,
		idSuffix:  newProxyRestoreIDSuffix(),
		want:      make(chan proxyRestoreSnapshot, 1),
		kick:      make(chan struct{}, 1),
		results:   make(chan proxyDialResult, 1),
		verdicts:  make(chan bool, 1),
	}
}

// stopDialing is the relay's verdict for a restored client it installed, or
// for one it closed because it is already connected. Snapshots and kicks
// queued while the client was pending describe the disconnected state, so
// they are dropped and the dialer goes idle until the relay asks again.
func (d *proxyDialer) stopDialing() {
	select {
	case <-d.want:
	default:
	}
	select {
	case <-d.kick:
	default:
	}
	d.verdicts <- true
}

// dialAgain is the relay's verdict for a restored client it closed because
// the host's protocol state changed. The relay queues the newest snapshot
// first; the dialer dials for it at once.
func (d *proxyDialer) dialAgain() {
	d.verdicts <- false
}

func (d *proxyDialer) run(ctx context.Context) {
	for {
		var snapshot proxyRestoreSnapshot
		select {
		case <-ctx.Done():
			return
		case snapshot = <-d.want:
		}
		d.connect(ctx, snapshot)
	}
}

// connect dials until the relay installs a restored client or ctx ends. The
// first attempt is immediate; failures back off, and a kick or a newer
// snapshot cuts the wait short. After handing over a client it waits for the
// relay's verdict before it dials again.
func (d *proxyDialer) connect(ctx context.Context, snapshot proxyRestoreSnapshot) {
	var delay time.Duration
	for {
		select {
		case snapshot = <-d.want:
		default:
		}
		result := d.attempt(snapshot)
		if ctx.Err() != nil {
			if result.client != nil {
				_ = result.client.Close()
			}
			return
		}
		if result.client != nil {
			select {
			case newer := <-d.want:
				// The host's protocol state changed during the restore.
				_ = result.client.Close()
				snapshot = newer
				continue
			default:
			}
			select {
			case d.results <- result:
			case <-ctx.Done():
				_ = result.client.Close()
				return
			}
			// Until the relay decides, a state change only queues a
			// snapshot; nothing is dialed.
			select {
			case installed := <-d.verdicts:
				if installed {
					return
				}
			case <-ctx.Done():
				return
			}
			// The relay closed the client as stale and queued the newest
			// snapshot when it still wants a connection.
			select {
			case snapshot = <-d.want:
				delay = 0
				continue
			default:
				return
			}
		}
		var wait time.Duration
		if errors.Is(result.err, daemon.ErrProtocolVersionMismatch) {
			// An incompatible daemon does not go away by itself: the relay
			// must learn of it, and the next check waits the mismatch retry.
			select {
			case d.results <- result:
			case <-ctx.Done():
				return
			}
			delay = 0
			wait = d.timings.mismatchRetry
		} else {
			// Report the failure without waiting: the relay only uses the
			// latest error to describe the outage.
			select {
			case d.results <- result:
			default:
			}
			delay = nextProxyBackoff(delay, d.timings)
			wait = delay
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-d.kick:
			timer.Stop()
		case snapshot = <-d.want:
			timer.Stop()
		}
	}
}

func (d *proxyDialer) attempt(snapshot proxyRestoreSnapshot) proxyDialResult {
	result := proxyDialResult{stateGen: snapshot.stateGen}
	client, err := d.dial(d.handshake)
	if err != nil {
		result.err = err
		return result
	}
	if client == nil {
		result.err = daemon.ErrDaemonUnavailable
		return result
	}
	result.preserved = proxySessionPreserved(snapshot.previousInstance, d.handshake.LogicalSessionID, client)
	if !result.preserved {
		prelude, planningRestored, err := restoreProxyProtocol(client, snapshot, d.idSuffix, d.timings.replayHold)
		if err != nil {
			_ = client.Close()
			result.err = fmt.Errorf("restore MCP protocol state: %w", err)
			return result
		}
		result.prelude = prelude
		result.planningRestored = planningRestored
	}
	if len(snapshot.listen) > 0 {
		ack, ended, frames, err := reopenProxyListen(client, snapshot.listen, d.timings.replayHold)
		if err != nil {
			_ = client.Close()
			return proxyDialResult{stateGen: snapshot.stateGen, err: fmt.Errorf("re-open subscriptions/listen: %w", err)}
		}
		result.prelude = append(result.prelude, frames...)
		result.listenAck, result.listenEnded = ack, ended
	}
	result.client = client
	return result
}

// reopenProxyListen sends the host's subscriptions/listen, with the host's
// own id, and reads until the daemon acknowledges it or answers it. A
// response means the daemon rejected or closed the listen. Other frames are
// returned in order. The exchange is bounded by deadline.
func reopenProxyListen(client *daemon.Client, listen []byte, deadline time.Duration) (ack, ended []byte, prelude [][]byte, err error) {
	key, ok := proxyRequestIDKey(listen)
	if !ok {
		return nil, nil, nil, errors.New("listen request has no usable id")
	}
	if client.Conn != nil {
		if deadlineErr := client.Conn.SetDeadline(time.Now().Add(deadline)); deadlineErr != nil {
			return nil, nil, nil, fmt.Errorf("set listen re-open deadline: %w", deadlineErr)
		}
		defer func() {
			if clearErr := client.Conn.SetDeadline(time.Time{}); clearErr != nil && err == nil {
				err = fmt.Errorf("clear listen re-open deadline: %w", clearErr)
			}
		}()
	}
	if err := client.WriteMCPFrame(bytes.TrimSpace(listen)); err != nil {
		return nil, nil, nil, err
	}
	for {
		frame, readErr := client.ReadMCPFrame()
		if readErr != nil {
			return nil, nil, prelude, readErr
		}
		if gotKey, isResponse := responseIDKey(frame); isResponse && gotKey == key {
			return nil, frame, prelude, nil
		}
		if gotKey, isAck := proxyListenAckKey(frame); isAck && gotKey == key {
			return frame, nil, prelude, nil
		}
		prelude = append(prelude, frame)
	}
}

// proxySessionPreserved reports whether client reached the daemon instance the
// session last used and that instance kept the logical session.
func proxySessionPreserved(previousInstance, logicalSessionID string, client *daemon.Client) bool {
	return previousInstance != "" &&
		client.Ack.DaemonInstance == previousInstance &&
		logicalSessionID != "" &&
		client.Ack.SessionID == logicalSessionID
}

// restoreProxyProtocol gives a new daemon instance the host's protocol state:
// its initialize and initialized (or its server/discover), then its last
// planning-mode toggle. The whole exchange is bounded by deadline. Frames the
// daemon sends meanwhile are returned in order as the prelude. A rejected
// planning toggle is not an error: planningRestored reports it, and the relay
// treats planning mode as lost.
func restoreProxyProtocol(client *daemon.Client, snapshot proxyRestoreSnapshot, idSuffix string, deadline time.Duration) (prelude [][]byte, planningRestored bool, err error) {
	if len(snapshot.initialize) == 0 && len(snapshot.planning) == 0 {
		return nil, false, nil
	}
	if client.Conn != nil {
		if deadlineErr := client.Conn.SetDeadline(time.Now().Add(deadline)); deadlineErr != nil {
			return nil, false, fmt.Errorf("set protocol restore deadline: %w", deadlineErr)
		}
		defer func() {
			if clearErr := client.Conn.SetDeadline(time.Time{}); clearErr != nil && err == nil {
				err = fmt.Errorf("clear protocol restore deadline: %w", clearErr)
			}
		}()
	}

	if len(snapshot.initialize) > 0 {
		response, frames, callErr := proxyRestoreCall(client, snapshot.initialize, "gortex-reconnect-initialize-"+idSuffix)
		prelude = append(prelude, frames...)
		if callErr != nil {
			return prelude, false, callErr
		}
		if rejected := jsonRPCErrorText(response); rejected != "" {
			return prelude, false, fmt.Errorf("initialize rejected: %s", rejected)
		}
		initialized := bytes.TrimSpace(snapshot.initialized)
		if len(initialized) == 0 && peekFrameMethod(snapshot.initialize) != "server/discover" {
			initialized = []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		}
		if len(initialized) > 0 {
			if writeErr := client.WriteMCPFrame(initialized); writeErr != nil {
				return prelude, false, writeErr
			}
		}
	}

	if len(snapshot.planning) > 0 {
		response, frames, callErr := proxyRestoreCall(client, snapshot.planning, "gortex-reconnect-planning-"+idSuffix)
		prelude = append(prelude, frames...)
		if callErr != nil {
			return prelude, false, callErr
		}
		planningRestored = proxyToolCallSucceeded(response)
	}
	return prelude, planningRestored, nil
}

// proxyRestoreCall sends frame under the restore id and reads until the
// matching response. Notifications and server-initiated requests may legally
// arrive first; they are returned in order so the host still receives them.
func proxyRestoreCall(client *daemon.Client, frame []byte, id string) (response []byte, prelude [][]byte, err error) {
	request, key, err := proxyFrameWithID(frame, id)
	if err != nil {
		return nil, nil, err
	}
	if err := client.WriteMCPFrame(request); err != nil {
		return nil, nil, err
	}
	for {
		response, err = client.ReadMCPFrame()
		if err != nil {
			return nil, prelude, err
		}
		if gotKey, ok := responseIDKey(response); ok && gotKey == key {
			return response, prelude, nil
		}
		prelude = append(prelude, response)
	}
}

// proxyFrameWithID returns frame with its id replaced, and the canonical key
// of the new id.
func proxyFrameWithID(frame []byte, id string) ([]byte, string, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(frame, &envelope); err != nil {
		return nil, "", err
	}
	rawID, err := json.Marshal(id)
	if err != nil {
		return nil, "", err
	}
	envelope["id"] = rawID
	out, err := json.Marshal(envelope)
	if err != nil {
		return nil, "", err
	}
	key, ok := canonicalJSONRPCID(rawID)
	if !ok {
		return nil, "", fmt.Errorf("invalid restore request id %q", id)
	}
	return out, key, nil
}

// jsonRPCErrorText returns the raw error member of a JSON-RPC response, or ""
// when it has none.
func jsonRPCErrorText(response []byte) string {
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(response, &envelope) != nil {
		return "invalid response"
	}
	raw := bytes.TrimSpace(envelope.Error)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	return string(raw)
}

// proxyToolCallSucceeded reports whether a tools/call response carries a
// result that is not a tool error.
func proxyToolCallSucceeded(response []byte) bool {
	var envelope struct {
		Error  json.RawMessage `json:"error"`
		Result *struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if json.Unmarshal(response, &envelope) != nil {
		return false
	}
	if raw := bytes.TrimSpace(envelope.Error); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		return false
	}
	return envelope.Result != nil && !envelope.Result.IsError
}

func newProxyRestoreIDSuffix() string {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(raw[:])
}
