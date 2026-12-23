package gateway

import (
	"context"
	"time"

	"github.com/keakon/chord-gateway/internal/im"
)

// The gateway follows every unfinished incoming transfer until it settles, so
// the user never has to poll it. A start hands its transfer to an observer;
// the resumer picks up transfers no observer follows, such as after a gateway
// restart or when an observer lost its binding lease.
const (
	takeoverResumeDelay    = 2 * time.Second
	takeoverResumeInterval = 30 * time.Second
	// Pending transfers are checked every second at first, then less often.
	takeoverFollowFastPeriod   = time.Minute
	takeoverFollowPendingDelay = 10 * time.Second
	takeoverFollowFailureDelay = 30 * time.Second
)

// takeoverFollowBaseDelay is the first wait between checks of a followed
// transfer.
func (m *ChordManager) takeoverFollowBaseDelay() time.Duration {
	if m != nil && m.takeoverFollowBase > 0 {
		return m.takeoverFollowBase
	}
	return time.Second
}

const takeoverFollowingText = "The gateway keeps checking and reports the result here."

func takeoverFollowKey(key, transferID string) string { return key + "\x00" + transferID }

// claimTakeoverFollow reserves following transferID on key. It fails when an
// observer already follows that transfer. The release function is idempotent.
func (r *NotificationRouter) claimTakeoverFollow(key, transferID string) (func(), bool) {
	id := takeoverFollowKey(key, transferID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.takeoverFollowers[id]; ok {
		return func() {}, false
	}
	if r.takeoverFollowers == nil {
		r.takeoverFollowers = make(map[string]struct{})
	}
	r.takeoverFollowers[id] = struct{}{}
	released := false
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !released {
			released = true
			delete(r.takeoverFollowers, id)
		}
	}, true
}

// takeoverFollowed reports whether an observer follows the binding's current
// transfer guard.
func (r *NotificationRouter) takeoverFollowed(key string) bool {
	if r.mgr == nil || r.mgr.transfers == nil {
		return false
	}
	record, ok, err := r.mgr.transfers.Get(key)
	if err != nil || !ok {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, followed := r.takeoverFollowers[takeoverFollowKey(key, record.Status.TransferID)]
	return followed
}

// takeoverNeedsFollow reports an incoming transfer whose outcome a later
// status query can still change.
func takeoverNeedsFollow(record sessionTransfer) bool {
	if record.Direction != "incoming" || record.activated() || record.Status.State == transferStatePrepareFailed {
		return false
	}
	return !ingressTakeoverDiagnostic(record.Status.State) || record.Status.RecoverableAction != transferActionManualRecovery
}

// takeoverFollowDelay returns the wait before the next check. A failed check
// backs off further than a transfer that is simply still running.
func takeoverFollowDelay(base, previous time.Duration, began time.Time, failed bool) time.Duration {
	switch {
	case failed:
		return min(max(previous*2, base), takeoverFollowFailureDelay)
	case time.Since(began) > takeoverFollowFastPeriod:
		return min(max(previous*2, base), takeoverFollowPendingDelay)
	}
	return base
}

// runTakeoverResumer follows unfinished incoming transfers that no observer
// watches until ctx ends.
func (r *NotificationRouter) runTakeoverResumer(ctx context.Context) {
	timer := time.NewTimer(takeoverResumeDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.mgr.shutdownSignal():
			return
		case <-timer.C:
		}
		r.resumeTakeoverFollowers()
		timer.Reset(takeoverResumeInterval)
	}
}

func (r *NotificationRouter) resumeTakeoverFollowers() {
	if r.mgr == nil || r.mgr.shuttingDown.Load() {
		return
	}
	for key, record := range r.mgr.transfers.Snapshot() {
		if takeoverNeedsFollow(record) {
			r.startTakeoverFollower(key, record)
		}
	}
}

// startTakeoverFollower follows record on key unless an observer already does
// or the chat cannot be reached yet; the resumer retries later.
func (r *NotificationRouter) startTakeoverFollower(key string, record sessionTransfer) bool {
	workspace, platform, chat := parseProcessKey(key)
	cfg := r.getConfig()
	if cfg == nil {
		return false
	}
	ws, err := cfg.ResolveWorkspace(platform, chat)
	if err != nil || ws == nil || ws.ID != workspace {
		return false
	}
	release, ok := r.claimTakeoverFollow(key, record.Status.TransferID)
	if !ok {
		return false
	}
	if platform == "console" || r.ingress == nil || r.admission == nil {
		operation, err := r.mgr.captureChatOperation(key)
		if err != nil {
			release()
			return false
		}
		go r.followTakeover(ws, chat, key, false, nil, operation, release, record.Status.TransferID)
		return true
	}
	msg, ok := r.takeoverFollowMessage(platform, chat, ws.ID)
	if !ok {
		release()
		return false
	}
	lease, _, _ := msg.AdmissionTicket().Gate.Snapshot()
	observe := func(parent context.Context) {
		r.observeIngressTakeover(parent, msg, lease, key, ws.Path, "", record, time.Time{}, false, nil, release)
	}
	if !r.ingress.goObserver(observe) {
		release()
		return false
	}
	return true
}

// takeoverFollowMessage authorizes the gateway to report a followed transfer
// to the chat owner, as if the owner had asked for its status.
func (r *NotificationRouter) takeoverFollowMessage(platform, chat, workspace string) (im.IncomingMessage, bool) {
	a := r.admission
	imCfg := r.getConfig().IMConfigByType(platform)
	if imCfg == nil || imCfg.OwnerIdentity() == nil {
		return im.IncomingMessage{}, false
	}
	owner := imCfg.OwnerIdentity()
	a.pairing.mu.Lock()
	state := a.pairing.platforms[platform]
	if state == nil || state.changed || state.account != owner.AccountID {
		a.pairing.mu.Unlock()
		return im.IncomingMessage{}, false
	}
	epoch := state.epoch
	a.pairing.mu.Unlock()
	identity := im.ChatIdentity{Platform: platform, AccountID: owner.AccountID, ChatID: chat}
	gate := a.gate(identity, workspace, epoch)
	if gate == nil {
		return im.IncomingMessage{}, false
	}
	lease, generation, phase := gate.Snapshot()
	if lease == nil || phase != "active" {
		return im.IncomingMessage{}, false
	}
	ticket := im.AdmissionTicket{Kind: "paired_task", Identity: identity, SenderID: owner.UserID, AccountEpoch: epoch, BindingGeneration: generation, ReceivedAt: time.Now(), Gate: gate}
	if !a.Valid(ticket) {
		return im.IncomingMessage{}, false
	}
	msg := im.IncomingMessage{IMType: platform, AccountID: owner.AccountID, ChatID: chat, SenderID: owner.UserID}
	msg.SetAdmissionTicket(&ticket)
	return msg, true
}
