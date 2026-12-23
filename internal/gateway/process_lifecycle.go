package gateway

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/keakon/golog/log"
)

const defaultAutoRestartDelay = 5 * time.Second

// beginGatewayStop performs the stop bookkeeping shared by TerminateGroup and
// StopAndWait: flag an interrupted transfer, mark the stop as gateway-issued
// (suppressing crash restarts), abandon pending inputs, and close stdin so
// chord exits gracefully. Every step is idempotent, so both stop paths can
// call it regardless of which wins the exitOnce race.
func (p *ChordProcess) beginGatewayStop() {
	p.markTransferInterrupted()
	p.mu.Lock()
	p.stoppedByGateway = true
	p.abandonPendingInputs()
	if p.stdin != nil {
		_ = p.stdin.Close()
		p.stdin = nil
	}
	p.mu.Unlock()
}

// TerminateGroup attempts to gracefully stop the chord process and, if needed,
// force-kill its whole process group.
func (p *ChordProcess) TerminateGroup(grace time.Duration) {
	if p == nil {
		return
	}
	p.exitOnce.Do(func() {
		p.beginGatewayStop()
		p.mu.Lock()
		cmd := p.cmd
		pgid := p.pgid
		p.mu.Unlock()

		// If no process, nothing to do.
		if cmd == nil || cmd.Process == nil {
			return
		}

		// Best-effort: send SIGTERM to process group.
		if pgid > 0 {
			_ = terminateProcessGroup(pgid)
		} else {
			_ = terminateProcess(cmd.Process)
		}

		// Wait for graceful exit up to grace.
		if grace <= 0 {
			grace = 2 * time.Second
		}
		done := make(chan struct{})
		go func() {
			p.waitAndRecordExit(cmd)
			close(done)
		}()

		select {
		case <-done:
			return
		case <-time.After(grace):
		}

		// Force kill.
		if pgid > 0 {
			_ = killProcessGroup(pgid)
		} else {
			_ = cmd.Process.Kill()
		}
	})
}

// errSessionStartFailed marks a process that exited on its own before its
// session was ready: a confirmed failure, not an unknown outcome.
var errSessionStartFailed = errors.New("chord exited before the session was ready")

// exitedOnItsOwn reports a disconnected process that the gateway did not stop.
func (p *ChordProcess) exitedOnItsOwn() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return (p.exited || p.stdin == nil && p.cmd != nil) && !p.stoppedByGateway
}

// waitSessionStarted waits until p reports the expected session, or reports
// errSessionStartFailed once it exits before doing so.
func (p *ChordProcess) waitSessionStarted(ctx context.Context, expected string) error {
	if p.readySignal != nil {
		select {
		case <-p.readySignal:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if p.exitedOnItsOwn() {
			return errSessionStartFailed
		}
		if session := strings.TrimSpace(p.State().SessionID); session != "" && session == strings.TrimSpace(expected) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// sessionStartFailureReason classifies Chord's startup error after the process
// exited. Raw stderr can carry host paths and process details, so only the
// category reaches IM; an unrecognized error keeps the generic category.
func (p *ChordProcess) sessionStartFailureReason(ctx context.Context) string {
	if p.waitDone != nil {
		select {
		case <-p.waitDone:
		case <-ctx.Done():
		}
	}
	p.mu.RLock()
	buf := p.stderr
	p.mu.RUnlock()
	text := ""
	if buf != nil {
		text = buf.String()
	}
	switch {
	case strings.Contains(text, "is already open in another Chord process"):
		return "session_in_use"
	case strings.Contains(text, "not found or has no messages"):
		return "session_not_found"
	case strings.Contains(text, "restore_failed"):
		return "session_resume_failed"
	}
	return "session_start_failed"
}

// handleExit cleans up when the chord process exits.
func (p *ChordProcess) handleExit() {
	p.mu.Lock()
	if p.readySignal != nil {
		p.readyOnce.Do(func() { close(p.readySignal) })
	}
	wasBusy := p.state.Busy
	p.state.PendingLocalShells = 0
	p.state.LocalShellStartedAt = time.Time{}
	p.state.setAgentBusy(false)
	p.state.resetTurnWindow()
	// Disconnection leaves Core outcomes unknown. Retain questions for explicit
	// retry after resynchronization rather than inventing answer outcomes.
	p.abandonPendingInputs()
	p.state.RunningJobs = 0
	p.state.UpdatedAt = time.Now().Format(time.RFC3339)
	if p.stdin != nil {
		p.stdin.Close()
		p.stdin = nil
	}
	if p.cancel != nil {
		p.cancel()
	}
	cmd := p.cmd
	pid := 0
	if cmd != nil && cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	p.mu.Unlock()
	exitCode := p.waitAndRecordExit(cmd)
	guarded := p.recordTransferExit(exitCode)

	p.mu.RLock()
	crashed := !p.stoppedByGateway && exitCode != sessionTransferExitCode
	autoRestart := crashed && p.autoRestart && !guarded
	key := p.key
	state := p.state
	state.Busy = wasBusy && crashed
	stderrBuf := p.stderr
	p.mu.RUnlock()

	// Read the stderr tail only after Wait completed: the copier may still be
	// draining before that, and the final bytes usually carry the crash
	// reason. The tail buffer locks internally; the field is read under p.mu.
	stderr := ""
	if stderrBuf != nil {
		stderr = stderrBuf.String()
	}
	// If this is an expected init failure (e.g. session lock), don't spam auto-restart.
	// Cobra prints errors to stderr; chord exits with code 1 on init errors.
	if strings.Contains(stderr, "acquire session lock") {
		autoRestart = false
	}

	log.Infof("[%v] chord process exited pid=%v exit_code=%v crashed=%v", processLogContext(key, state), pid, exitCode, crashed)
	if crashed && strings.TrimSpace(stderr) != "" {
		// Keep stderr short; full details are usually in chord.log.
		log.Warnf("[%v] chord process stderr pid=%v stderr=%v", processLogContext(key, state), pid, truncateStderrTail(stderr, 2000))
	}

	if p.onEvent != nil {
		p.onEvent(key, "exit", state)
	}

	if autoRestart {
		go func() {
			log.Infof("[%v] auto-restarting crashed chord process in %v", processLogContext(key, state), defaultAutoRestartDelay)
			if !p.waitAutoRestart(defaultAutoRestartDelay) {
				log.Infof("[%v] auto-restart cancelled: gateway is shutting down", processLogContext(key, state))
				return
			}
			if p.gate != nil {
				p.gate.OpMu.Lock()
				defer p.gate.OpMu.Unlock()
				current, _, phase := p.gate.Snapshot()
				if p.lease == nil || current != p.lease || phase != "active" || p.lease.Context().Err() != nil {
					return
				}
			}
			// Recheck the exact binding after the delay; a replacement owns its lifecycle.
			if p.mgr != nil && p.mgr.GetProcessForKey(key) != p {
				return
			}
			// Use the manager to respawn; it handles the procs map.
			if p.mgr != nil {
				if _, err := p.mgr.getOrSpawnForKeyChatLocked(key); err != nil {
					if errors.Is(err, ErrManagerShuttingDown) {
						log.Debugf("[%v] auto-restart skipped: %v", processLogContext(key, state), err)
					} else {
						log.Errorf("[%v] auto-restart failed error=%v", processLogContext(key, state), err)
					}
				} else {
					log.Infof("[%v] auto-restart succeeded", processLogContext(key, state))
				}
			}
		}()
	}
}

// waitAutoRestart blocks until delay elapses and reports whether the
// restart should proceed. Manager shutdown cancels the wait so a crashed
// process is not respawned and the goroutine does not outlive gateway shutdown
// by the whole delay.
func (p *ChordProcess) waitAutoRestart(delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-p.mgr.shutdownSignal():
		return false
	}
}

func (p *ChordProcess) transitionToIdle(updatedAt string, expirePending bool) {
	p.state.setAgentBusy(false)
	p.state.Phase = ""
	p.state.PhaseDetail = ""
	if expirePending {
		p.state.resetTurnWindow()
		p.state.ExpiredConfirm = p.state.PendingConfirm
	} else {
		p.state.ExpiredConfirm = nil
	}
	p.state.PendingConfirm = nil
	p.state.LastError = ""
	if strings.TrimSpace(updatedAt) == "" {
		p.state.UpdatedAt = time.Now().Format(time.RFC3339)
	} else {
		p.state.UpdatedAt = updatedAt
	}
}

// IdleCheckLoop periodically checks all processes and closes idle ones. It
// exits when the manager begins shutting down.
func (m *ChordManager) IdleCheckLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	shutdown := m.shutdownSignal()

	for {
		select {
		case <-shutdown:
			return
		case <-ticker.C:
		}
		timeout := m.Config().IdleTimeoutDuration()
		idle := m.collectIdleProcesses(timeout)

		// Close stdin for idle processes to let them exit gracefully.
		// Then, if they don't exit quickly, terminate the whole process group.
		for _, p := range idle {
			p.mu.Lock()
			if p.state.PendingConfirm != nil || p.state.pendingQuestionCount() > 0 {
				p.transitionToIdle(time.Now().Format(time.RFC3339), true)
				state := p.state
				p.mu.Unlock()
				if p.onEvent != nil {
					p.onEvent(p.key, "idle_timeout", state)
				}
			} else {
				p.mu.Unlock()
			}
			log.Infof("[%v] idle timeout, stopping chord process", processLogContext(p.key, p.State()))
			p.TerminateGroup(2 * time.Second)
		}
	}
}

func (m *ChordManager) collectIdleProcesses(timeout time.Duration) []*ChordProcess {
	m.mu.RLock()
	procs := make([]*ChordProcess, 0, len(m.procs))
	for _, p := range m.procs {
		procs = append(procs, p)
	}
	m.mu.RUnlock()

	// Bound the entire refresh sweep, including unresponsive children. Status
	// replies retain the existing idle-clock semantics; confirmed empty sessions
	// become eligible after that quiet period without manual /status requests.
	refreshCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	candidates := make([]*ChordProcess, 0)
	for _, p := range procs {
		p.mu.RLock()
		expired := !p.inputBlockedLocked() && time.Since(p.lastActivity) > timeout
		p.mu.RUnlock()
		if expired {
			if err := p.refreshPendingInputStatus(refreshCtx); err != nil {
				continue
			}
		}
		p.mu.RLock()
		if !p.inputBlockedLocked() && !p.hasGuardedInputsLocked() && p.state.RunningJobs == 0 && p.state.PendingLocalShells == 0 && time.Since(p.lastActivity) > timeout {
			candidates = append(candidates, p)
		}
		p.mu.RUnlock()
	}
	// Remove only the exact processes inspected above. A process may have
	// been replaced under the same key while the snapshot was checked.
	idle := make([]*ChordProcess, 0, len(candidates))
	for _, p := range candidates {
		p.mu.Lock()
		m.mu.Lock()
		if !p.inputBlockedLocked() && !p.hasGuardedInputsLocked() && m.procs[p.key] == p && p.state.RunningJobs == 0 && p.state.PendingLocalShells == 0 && time.Since(p.lastActivity) > timeout {
			p.cancelDeliveryLocked()
			delete(m.procs, p.key)
			idle = append(idle, p)
		}
		m.mu.Unlock()
		p.mu.Unlock()
	}
	return idle
}
