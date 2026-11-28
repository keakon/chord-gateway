package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/keakon/chord-gateway/internal/im"
)

func (r *NotificationRouter) ingressRouteIdentity(id im.ChatIdentity) (digest, workspace, session string, err error) {
	cfg := r.getConfig()
	if cfg == nil {
		return "", "", "", im.ErrPairingDenied
	}
	imCfg := cfg.IMConfigByType(id.Platform)
	if imCfg == nil || imCfg.OwnerIdentity() == nil || imCfg.OwnerIdentity().AccountID != id.AccountID {
		return "", "", "", im.ErrPairingDenied
	}
	ws, e := cfg.ResolveWorkspace(id.Platform, id.ChatID)
	if e != nil || ws == nil {
		return "", "", "", im.ErrPairingDenied
	}
	path, _, e := canonicalBindingDirectory(ws.Path)
	if e != nil {
		return "", "", "", e
	}
	data, _ := json.Marshal([]string{id.Platform, id.AccountID, imCfg.OwnerIdentity().UserID, id.ChatID, ws.ID, path})
	sum := sha256.Sum256(data)
	key := (processKey{workspaceID: ws.ID, imType: id.Platform, chatID: id.ChatID}).String()
	if r.mgr.pins != nil {
		session = r.mgr.pins.Get(pinKeyForBinding(key))
	}
	return hex.EncodeToString(sum[:]), ws.ID, session, nil
}

// beginIngressRouteChange runs under the same gate as config mutation and stdin.
// Failed changes retain the new revision; a changing route refuses new tasks
// until it settles.
func (r *NotificationRouter) beginIngressRouteChange(ctx context.Context, id im.ChatIdentity) (func() error, error) {
	return r.beginIngressRecoveryChange(ctx, id, "")
}

func (r *NotificationRouter) beginIngressRecoveryChange(ctx context.Context, id im.ChatIdentity, transferID string) (func() error, error) {
	_, finish, err := r.beginIngressRouteChangeWithRevision(ctx, id, transferID)
	return finish, err
}

func (r *NotificationRouter) beginIngressRouteChangeWithRevision(ctx context.Context, id im.ChatIdentity, transferID string) (string, func() error, error) {
	if r.ingressStore == nil {
		return "", func() error { return nil }, nil
	}
	route, err := r.ingressStore.GetRoute(id)
	if errors.Is(err, errIngressMissing) {
		return "", func() error { return nil }, nil
	}
	if err != nil {
		return "", nil, err
	}
	if route.Revision == "" {
		return "", func() error { return nil }, nil
	}
	route, err = r.ingressStore.beginRouteChange(ctx, id, transferID)
	if err != nil {
		return "", nil, err
	}
	return route.Revision, func() error {
		// Cleanup owns its own budget: the operation may have timed out or
		// lost its lease while it owned this revision.
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		digest, workspace, session, err := r.ingressRouteIdentity(id)
		if err != nil {
			imCfg := r.getConfig().IMConfigByType(id.Platform)
			if imCfg == nil || imCfg.Bindings()[id.ChatID] != "" || imCfg.OwnerIdentity() != nil && imCfg.OwnerIdentity().AccountID != id.AccountID {
				return err
			}
			// A failed first bind still has an authoritative unbound target.
			// Settle that target with the new revision so pairing can be retried.
		}
		return r.ingressStore.FinishRouteChange(finishCtx, id, route.Revision, digest, workspace, session)
	}, nil
}

func (r *NotificationRouter) enqueueIngressReply(msg im.IncomingMessage, text string) outboundEnqueueResult {
	recordDrop := func(reason string) {
		if r.ingressStore != nil {
			r.ingressStore.metrics.record(msg.IMType, "reply_dropped", reason)
		}
	}
	if r.outbound == nil {
		recordDrop("outbound_closed")
		return outboundClosed
	}
	if msg.AdmissionTicket() == nil || r.admission == nil || !r.admission.Valid(*msg.AdmissionTicket()) {
		recordDrop("authorization_changed")
		return outboundClosed
	}
	// The producer may reuse its message/ticket after enqueue returns.
	// Every deferred permission check uses this operation's frozen ticket.
	ticketSnapshot := *msg.AdmissionTicket()
	msg.SetAdmissionTicket(&ticketSnapshot)
	deadline := time.Now().Add(im.IMControlSendTimeout)
	var send func(context.Context) error
	if msg.AdmissionTicket().Kind == "owner_unbound" || msg.AdmissionTicket().Kind == "paired_bind" || msg.AdmissionTicket().IsPairingHint() {
		ticket := *msg.AdmissionTicket()
		expires := ticket.ReceivedAt.Add(30 * time.Second)
		if expires.Before(deadline) {
			deadline = expires
		}
		permit := im.ReplyPermit{Identity: ticket.Identity, SenderID: ticket.SenderID, AccountEpoch: ticket.AccountEpoch, RequestID: msg.MessageID, Kind: "owner", ExpiresAt: deadline, Ticket: ticket}
		send = func(ctx context.Context) error { return r.SendFlowReply(ctx, permit, text) }
	} else {
		ws, err := r.getConfig().ResolveWorkspace(msg.IMType, msg.ChatID)
		if err != nil || ws == nil {
			recordDrop("authorization_changed")
			return outboundClosed
		}
		target, ok := r.targetForKey((processKey{workspaceID: ws.ID, imType: msg.IMType, chatID: msg.ChatID}).String())
		if !ok || target.Identity.AccountID != msg.AccountID {
			recordDrop("authorization_changed")
			return outboundClosed
		}
		send = func(ctx context.Context) error { return r.SendBound(ctx, target, text) }
	}
	result := r.outbound.enqueue(compositeKey(msg.IMType, msg.AccountID, msg.ChatID), func() {
		if !r.admission.Valid(*msg.AdmissionTicket()) {
			recordDrop("authorization_changed")
			return
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		if ctx.Err() != nil {
			recordDrop("reply_expired")
			return
		}
		if send(ctx) != nil {
			recordDrop("delivery_failed")
		}
	})
	switch result {
	case outboundFull:
		recordDrop("outbound_full")
	case outboundClosed:
		recordDrop("outbound_closed")
	}
	return result
}
