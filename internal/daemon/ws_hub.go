package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	pollLeaseTTL        = 90 * time.Second
	pollMaxEntries      = 32
	pollMaxQueuePerInst = 16
	pollMaxWaitMs       = 25000
)

type wsClient struct {
	token        string
	isWorkbench  bool
	isPoll       bool
	installID    string
	version      string
	browserID    string
	browserLabel string
	disabled     atomic.Bool
	pollLease    *pollState
	send         chan []byte
	stopOnce     sync.Once
	stopCh       chan struct{}
	stopReason   atomic.Int32 // 0=normal closing, 1=expired/revoked (1008 PolicyViolation)
}

func drainSend(ch chan []byte) [][]byte {
	var out [][]byte
	for {
		select {
		case msg := <-ch:
			out = append(out, msg)
		default:
			return out
		}
	}
}

type pollState struct {
	token        string
	tokenExp     time.Time
	installID    string
	version      string
	browserID    string
	browserLabel string
	disabled     bool
	expiresAt    time.Time
	queue        [][]byte
}

type wsInstallInfo struct {
	ConnectedCount int
	Version        string
	BrowserID      string
	BrowserLabel   string
}

func (c *wsClient) stop(reason int32) {
	if reason != 0 {
		c.stopReason.Store(reason)
	}
	c.stopOnce.Do(func() { close(c.stopCh) })
}

type wsHub struct {
	mu       sync.Mutex
	closed   bool
	clients  map[*wsClient]struct{}
	polls    map[string]*pollState
	baseCtx  context.Context
	cancelFn context.CancelFunc
	wg       sync.WaitGroup
}

func newWSHub() *wsHub {
	ctx, cancel := context.WithCancel(context.Background())
	return &wsHub{
		clients:  map[*wsClient]struct{}{},
		polls:    map[string]*pollState{},
		baseCtx:  ctx,
		cancelFn: cancel,
	}
}

func (h *wsHub) acceptPreAuth() (context.Context, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, false
	}
	h.wg.Add(1)
	return h.baseCtx, true
}

func (h *wsHub) donePreAuth() { h.wg.Done() }

func (h *wsHub) shutdownContext() context.Context { return h.baseCtx }

func pollLeaseExpiry(now, tokenExp time.Time) time.Time {
	lease := now.Add(pollLeaseTTL)
	if !tokenExp.IsZero() && tokenExp.Before(lease) {
		return tokenExp
	}
	return lease
}

func (h *wsHub) pruneExpiredPollsLocked(now time.Time) {
	for id, ps := range h.polls {
		if !ps.expiresAt.After(now) {
			delete(h.polls, id)
		}
	}
}

func (h *wsHub) hasActiveClientLocked(installID string) bool {
	if installID == "" {
		return false
	}
	for c := range h.clients {
		if !c.isWorkbench && c.installID == installID {
			return true
		}
	}
	return false
}

func (h *wsHub) enqueuePollLocked(ps *pollState, raw []byte) {
	if len(ps.queue) >= pollMaxQueuePerInst {
		copy(ps.queue, ps.queue[1:])
		ps.queue[len(ps.queue)-1] = raw
		return
	}
	ps.queue = append(ps.queue, raw)
}

func (h *wsHub) register(c *wsClient, checkValid func() (time.Time, bool)) (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return time.Time{}, false
	}
	exp, ok := checkValid()
	if !ok {
		return time.Time{}, false
	}
	if !c.isWorkbench && !c.isPoll && c.installID != "" {
		delete(h.polls, c.installID)
	}
	h.clients[c] = struct{}{}
	return exp, true
}

func (h *wsHub) remove(c *wsClient) {
	h.mu.Lock()
	delete(h.clients, c)
	h.mu.Unlock()
	c.stop(0)
}

func (h *wsHub) beginPoll(
	c *wsClient,
	wait bool,
	prepend [][]byte,
	reacquireFrame []byte,
	checkValid func() (time.Time, bool),
) (events [][]byte, parked bool, exp time.Time, statusChanged bool, authOK bool, closed bool) {
	var superseded []*wsClient

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, false, time.Time{}, false, false, true
	}
	exp, ok := checkValid()
	now := time.Now()
	if !ok || (!exp.IsZero() && !exp.After(now)) {
		h.mu.Unlock()
		return nil, false, time.Time{}, false, false, false
	}

	h.pruneExpiredPollsLocked(now)
	ps, existed := h.polls[c.installID]
	wasOnline := existed || h.hasActiveClientLocked(c.installID)
	if !existed {
		if len(h.polls) >= pollMaxEntries {
			var oldestID string
			var oldestExp time.Time
			for id, entry := range h.polls {
				if oldestID == "" || entry.expiresAt.Before(oldestExp) {
					oldestID, oldestExp = id, entry.expiresAt
				}
			}
			if oldestID != "" {
				delete(h.polls, oldestID)
			}
		}
		ps = &pollState{installID: c.installID}
		h.polls[c.installID] = ps
	}
	c.pollLease = ps

	disabled := c.disabled.Load()
	metaChanged := !existed ||
		ps.version != c.version ||
		ps.browserID != c.browserID ||
		ps.browserLabel != c.browserLabel ||
		ps.disabled != disabled

	ps.token = c.token
	ps.tokenExp = exp
	ps.version = c.version
	ps.browserID = c.browserID
	ps.browserLabel = c.browserLabel
	ps.disabled = disabled
	ps.expiresAt = pollLeaseExpiry(now, exp)
	statusChanged = !wasOnline || metaChanged

	for existing := range h.clients {
		if existing.isPoll && existing.installID == c.installID {
			delete(h.clients, existing)
			superseded = append(superseded, existing)
			if existing.pollLease == ps {
				for _, msg := range drainSend(existing.send) {
					h.enqueuePollLocked(ps, msg)
				}
			}
		}
	}

	if !wasOnline && len(prepend) == 0 && len(reacquireFrame) > 0 {
		prepend = [][]byte{reacquireFrame}
	}

	if len(prepend) > 0 || len(ps.queue) > 0 {
		events = make([][]byte, 0, len(prepend)+len(ps.queue))
		events = append(events, prepend...)
		events = append(events, ps.queue...)
		ps.queue = nil
	}

	if len(events) == 0 && wait {
		h.clients[c] = struct{}{}
		parked = true
	}
	h.mu.Unlock()

	for _, old := range superseded {
		old.stop(0)
	}
	return events, parked, exp, statusChanged, true, false
}

func (h *wsHub) endPoll(c *wsClient, requeue bool) [][]byte {
	h.mu.Lock()
	delete(h.clients, c)
	var extra [][]byte
	if !requeue {
		extra = drainSend(c.send)
	}
	if !h.closed && c.installID != "" {
		if ps, ok := h.polls[c.installID]; ok && ps == c.pollLease {
			if now := time.Now(); !ps.tokenExp.IsZero() && !ps.tokenExp.After(now) {
				delete(h.polls, c.installID)
			} else {
				ps.expiresAt = pollLeaseExpiry(now, ps.tokenExp)
				if requeue {
					if buf := drainSend(c.send); len(buf) > 0 {
						merged := append(buf, ps.queue...)
						if len(merged) > pollMaxQueuePerInst {
							merged = merged[len(merged)-pollMaxQueuePerInst:]
						}
						ps.queue = merged
					}
				}
			}
		}
	}
	h.mu.Unlock()
	c.stop(0)
	return extra
}

func (h *wsHub) abortPoll(c *wsClient)           { h.endPoll(c, true) }
func (h *wsHub) finishPoll(c *wsClient) [][]byte { return h.endPoll(c, false) }

func (h *wsHub) clearPoll(installID string) bool {
	installID = strings.TrimSpace(installID)
	if installID == "" {
		return false
	}
	h.mu.Lock()
	_, existed := h.polls[installID]
	delete(h.polls, installID)
	h.mu.Unlock()
	return existed
}

func (h *wsHub) revokeToken(tok string) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return
	}
	h.mu.Lock()
	var targets []*wsClient
	for c := range h.clients {
		if c.token == tok {
			targets = append(targets, c)
		}
	}
	for id, ps := range h.polls {
		if ps.token == tok {
			delete(h.polls, id)
		}
	}
	h.mu.Unlock()
	for _, c := range targets {
		c.stop(1)
	}
}

func (h *wsHub) closeAll() {
	h.mu.Lock()
	h.closed = true
	clear(h.polls)
	targets := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.Unlock()
	for _, c := range targets {
		c.stop(0)
	}
	h.cancelFn()
	h.wg.Wait()
}

func (h *wsHub) extensionCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneExpiredPollsLocked(time.Now())
	seenInstalls := map[string]struct{}{}
	n := 0
	for c := range h.clients {
		if c.isWorkbench {
			continue
		}
		if c.installID != "" {
			if _, dup := seenInstalls[c.installID]; dup {
				continue
			}
			seenInstalls[c.installID] = struct{}{}
		}
		n++
	}
	for id := range h.polls {
		if _, dup := seenInstalls[id]; dup {
			continue
		}
		seenInstalls[id] = struct{}{}
		n++
	}
	return n
}

func (h *wsHub) broadcast(payload any, extensionsOnly bool) int {
	return h.broadcastFiltered(payload, func(c *wsClient) bool {
		return !extensionsOnly || !c.isWorkbench
	})
}

func (h *wsHub) broadcastFiltered(payload any, allow func(*wsClient) bool) int {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneExpiredPollsLocked(time.Now())

	activeInstalls := map[string]struct{}{}
	delivered := 0
	for c := range h.clients {
		if !c.isWorkbench && c.installID != "" {
			activeInstalls[c.installID] = struct{}{}
		}
		if allow != nil && !allow(c) {
			continue
		}
		select {
		case c.send <- raw:
			delivered++
		default:
		}
	}
	for id, ps := range h.polls {
		if _, hasActive := activeInstalls[id]; hasActive {
			continue
		}
		if allow != nil {
			var probe wsClient
			probe.token = ps.token
			probe.isPoll = true
			probe.installID = ps.installID
			probe.version = ps.version
			probe.browserID = ps.browserID
			probe.browserLabel = ps.browserLabel
			probe.disabled.Store(ps.disabled)
			if !allow(&probe) {
				continue
			}
		}
		h.enqueuePollLocked(ps, raw)
		delivered++
	}
	return delivered
}

func (h *wsHub) sendToExtension(installID string, payload any) int {
	installID = strings.TrimSpace(installID)
	return h.broadcastFiltered(payload, func(c *wsClient) bool {
		if c.isWorkbench {
			return false
		}
		if installID == "" {
			return true
		}
		return c.installID == installID
	})
}

func (h *wsHub) setInstallEnabled(installID string, enabled bool) int {
	installID = strings.TrimSpace(installID)
	if installID == "" {
		return 0
	}
	raw, err := json.Marshal(map[string]any{"type": "install_state", "enabled": enabled})
	if err != nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneExpiredPollsLocked(time.Now())

	delivered := 0
	hasActive := false
	for c := range h.clients {
		if c.isWorkbench || c.installID != installID {
			continue
		}
		hasActive = true
		c.disabled.Store(!enabled)
		select {
		case c.send <- raw:
			delivered++
		default:
		}
	}
	if ps, ok := h.polls[installID]; ok {
		ps.disabled = !enabled
		if !hasActive {
			h.enqueuePollLocked(ps, raw)
			delivered++
		}
	}
	return delivered
}

func (h *wsHub) unpairInstall(installID string) int {
	installID = strings.TrimSpace(installID)
	if installID == "" {
		return 0
	}
	raw, _ := json.Marshal(map[string]string{"type": "unpair"})
	h.mu.Lock()
	h.pruneExpiredPollsLocked(time.Now())

	var targets []*wsClient
	delivered := 0
	for c := range h.clients {
		if !c.isWorkbench && c.installID == installID {
			targets = append(targets, c)
			select {
			case c.send <- raw:
				delivered++
			default:
			}
		}
	}
	if _, ok := h.polls[installID]; ok {
		if len(targets) == 0 {
			delivered++
		}
		delete(h.polls, installID)
	}
	h.mu.Unlock()

	for _, c := range targets {
		time.AfterFunc(120*time.Millisecond, func() { c.stop(0) })
	}
	return delivered
}

func (h *wsHub) onlineInstalls() map[string]wsInstallInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneExpiredPollsLocked(time.Now())
	out := map[string]wsInstallInfo{}
	for c := range h.clients {
		if c.isWorkbench || c.installID == "" {
			continue
		}
		info := out[c.installID]
		info.ConnectedCount++
		if c.version != "" {
			info.Version = c.version
		}
		if c.browserID != "" {
			info.BrowserID = c.browserID
		}
		if c.browserLabel != "" {
			info.BrowserLabel = c.browserLabel
		}
		out[c.installID] = info
	}
	for id, ps := range h.polls {
		if _, exists := out[id]; exists {
			continue
		}
		out[id] = wsInstallInfo{
			ConnectedCount: 1,
			Version:        ps.version,
			BrowserID:      ps.browserID,
			BrowserLabel:   ps.browserLabel,
		}
	}
	return out
}
