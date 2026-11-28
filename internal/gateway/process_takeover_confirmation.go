package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	transferConfirmCommand = "session_transfer_confirm"
	transferConfirmedEvent = "session_transfer_confirmed"
	transferStateActivated = "activated"
)

type takeoverActivation struct {
	TransferID         string `json:"transfer_id"`
	SessionID          string `json:"session_id"`
	SourceRuntimeID    string `json:"source_runtime_id"`
	SourceSessionEpoch uint64 `json:"source_session_epoch"`
	Workspace          string `json:"workspace"`
	TargetKind         string `json:"target_kind"`
	TargetInstanceID   string `json:"target_instance_id"`
	CheckpointID       string `json:"checkpoint_id"`
	TargetRuntimeID    string `json:"target_runtime_id"`
	TargetSessionEpoch uint64 `json:"target_session_epoch"`
}

type takeoverConfirmation struct {
	activation takeoverActivation
	reply      chan string
}

func (p *ChordProcess) takeoverActivationLocked(status TransferStatus) takeoverActivation {
	return takeoverActivation{
		TransferID: status.TransferID, SessionID: status.SessionID, SourceRuntimeID: status.SourceRuntimeID,
		SourceSessionEpoch: status.SourceSessionEpoch, Workspace: status.Workspace, TargetKind: status.TargetKind,
		TargetInstanceID: status.TargetInstanceID, CheckpointID: status.CheckpointID,
		TargetRuntimeID: p.runtimeID, TargetSessionEpoch: p.sessionEpoch,
	}
}

func (p *ChordProcess) matchesTakeoverTargetLocked(a takeoverActivation) bool {
	return p.stdin != nil && !p.exited && !p.stoppedByGateway &&
		a.TargetRuntimeID != "" && p.runtimeID == a.TargetRuntimeID && p.sessionEpoch == a.TargetSessionEpoch &&
		a.CheckpointID != "" && p.expectedCheckpointID == a.CheckpointID &&
		p.state.SessionID == a.SessionID && p.workspacePath == a.Workspace &&
		p.restoringTransferID == a.TransferID && p.bindingInstanceID == a.TargetInstanceID
}

func (p *ChordProcess) confirmTransferredBinding(ctx context.Context, status TransferStatus) (takeoverActivation, error) {
	p.mu.Lock()
	activation := p.takeoverActivationLocked(status)
	if !p.matchesTakeoverTargetLocked(activation) {
		p.mu.Unlock()
		return activation, errors.New("target disconnected before takeover confirmation")
	}
	req := &takeoverConfirmation{activation: activation, reply: make(chan string, 1)}
	p.transferConfirmation = req
	data, err := json.Marshal(struct {
		Type string `json:"type"`
		takeoverActivation
	}{Type: transferConfirmCommand, takeoverActivation: activation})
	if err == nil {
		err = p.writeCommandLocked(data)
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.transferConfirmation = nil
		p.mu.Unlock()
	}()
	if err != nil {
		return activation, fmt.Errorf("send takeover confirmation: %w", err)
	}
	select {
	case failure := <-req.reply:
		if failure != "" {
			return activation, fmt.Errorf("target refused takeover confirmation: %s", failure)
		}
		return activation, ctx.Err()
	case <-p.waitDone:
		return activation, errors.New("target exited before takeover confirmation")
	case <-p.mgr.shutdownSignal():
		return activation, ErrManagerShuttingDown
	case <-ctx.Done():
		return activation, fmt.Errorf("target takeover confirmation unknown; check /takeover status: %w", ctx.Err())
	}
}

func (p *ChordProcess) receiveTakeoverConfirmation(env *HeadlessEnvelope) {
	var ack struct {
		takeoverActivation
		Error string `json:"error"`
	}
	if err := json.Unmarshal(env.Payload, &ack); err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if req := p.transferConfirmation; req != nil && req.activation == ack.takeoverActivation && p.matchesTakeoverTargetLocked(req.activation) {
		select {
		case req.reply <- ack.Error:
		default:
		}
	}
}
