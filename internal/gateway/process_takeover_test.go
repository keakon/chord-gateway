package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord-gateway/config"
)

func newTakeoverTestProcess(t *testing.T) (*ChordManager, *ChordProcess, *captureWriteCloser) {
	t.Helper()
	m := newTestChordManager(testConfig())
	m.transfers = newSessionTransferStore(t.TempDir())
	m.pins = newSessionPinStore(t.TempDir())
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	w := &captureWriteCloser{}
	p := &ChordProcess{mgr: m, key: key, stdin: w, runtimeID: "runtime-1", sessionEpoch: 1, bindingInstanceID: "binding-1", workspacePath: "/workspace", autoRestart: true, eventLogf: func(string, ...any) {}}
	p.state.SessionID = "session-1"
	p.state.BindingInstanceID = p.bindingInstanceID
	m.procs[key] = p
	return m, p, w
}

func takeoverEnvelope(t *testing.T, event string, status TransferStatus) *HeadlessEnvelope {
	t.Helper()
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	return &HeadlessEnvelope{Type: event, Payload: data}
}

func takeoverCommands(t *testing.T, w *captureWriteCloser) []map[string]any {
	t.Helper()
	var result []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(w.String()), "\n") {
		if line == "" {
			continue
		}
		var command map[string]any
		if err := json.Unmarshal([]byte(line), &command); err != nil {
			t.Fatal(err)
		}
		result = append(result, command)
	}
	return result
}

func TestTransferPreparationOrdersInputsAndRetainsUnconfirmedReceipts(t *testing.T) {
	m, p, w := newTakeoverTestProcess(t)
	if err := m.pins.Set(p.key, p.state.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := p.SendUserMessage("queued instruction"); err != nil {
		t.Fatal(err)
	}
	commands := takeoverCommands(t, w)
	id := commands[0]["request_id"].(string)
	status := takeoverTestRecord("preparing").Status
	p.processEnvelope(takeoverEnvelope(t, "session_transfer_preparing", status))
	commands = takeoverCommands(t, w)
	if len(commands) != 2 || commands[0]["type"] != "send" || commands[1]["type"] != "session_transfer_prepared" || commands[1]["accepted"] != true {
		t.Fatalf("command order=%#v", commands)
	}
	if !m.transferBlocked(p.key) {
		t.Fatal("ACK preceded persistent guard")
	}
	if err := p.SendUserMessage("too late"); !errors.Is(err, ErrSessionTransferred) {
		t.Fatalf("late input error=%v", err)
	}
	if err := p.SendCommand(map[string]any{"type": "image_begin"}); !errors.Is(err, ErrSessionTransferred) {
		t.Fatalf("late image error=%v", err)
	}
	p.processEnvelope(takeoverEnvelope(t, "session_transfer_saved", status))
	guarded, _, _ := m.transfers.Get(p.key)
	if guarded.Status.State != "preparing" || m.pins.Get(p.key) != "session-1" || len(p.pendingInputs) != 1 {
		t.Fatal("saved accepted before pending receipt resolved")
	}
	receipt, _ := json.Marshal(InputResultPayload{RequestID: id, Status: inputQueued})
	p.processEnvelope(&HeadlessEnvelope{Type: "input_result", Payload: receipt})
	p.processEnvelope(takeoverEnvelope(t, "session_transfer_saved", status))
	guarded, _, _ = m.transfers.Get(p.key)
	if guarded.Status.State != "saved" || m.pins.Get(p.key) != "" || len(p.pendingInputs) != 0 {
		t.Fatalf("confirmed save=%#v pin=%q pending=%d", guarded, m.pins.Get(p.key), len(p.pendingInputs))
	}
	// A delayed release from this source must not clear the replacement pin.
	if err := m.pins.Set(p.key, "session-new"); err != nil {
		t.Fatal(err)
	}
	p.processEnvelope(takeoverEnvelope(t, "session_transfer_released", status))
	if m.pins.Get(p.key) != "session-new" {
		t.Fatal("old release cleared replacement pin")
	}
}

func TestTransferPreparationWriterFailureRejectsACKAndBlocksSend(t *testing.T) {
	m, p, w := newTakeoverTestProcess(t)
	m.transfers.writer = func(string, []byte) error { return errors.New("disk unavailable") }
	p.processEnvelope(takeoverEnvelope(t, "session_transfer_preparing", takeoverTestRecord("preparing").Status))
	commands := takeoverCommands(t, w)
	if len(commands) != 1 || commands[0]["accepted"] != false || commands[0]["error_code"] != "persistence_failed" {
		t.Fatalf("failure ACK=%#v", commands)
	}
	if err := p.SendUserMessage("late instruction"); !errors.Is(err, ErrSessionTransferred) {
		t.Fatalf("input reopened on uncertain Preparation: %v", err)
	}
	if _, err := m.GetOrSpawnForKey(p.key); !errors.Is(err, ErrSessionTransferred) {
		t.Fatalf("manager ignored failed preparation guard: %v", err)
	}
	if p.State().LastTransportError == nil {
		t.Fatal("persistence failure was hidden")
	}
}

func TestTransferPreparationRejectsStaleSourceIdentity(t *testing.T) {
	m, p, w := newTakeoverTestProcess(t)
	status := takeoverTestRecord("preparing").Status
	status.SourceRuntimeID = "runtime-old"
	p.processEnvelope(takeoverEnvelope(t, "session_transfer_preparing", status))
	if m.transferBlocked(p.key) || p.transferActive() || w.String() != "" {
		t.Fatal("stale source froze current binding or received ACK")
	}
	if err := p.SendUserMessage("current instruction"); err != nil {
		t.Fatal(err)
	}
}

func TestTransferExitCodeWithoutEventsPreventsRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake source uses a POSIX shell")
	}
	m, p, _ := newTakeoverTestProcess(t)
	command := exec.Command("/bin/sh", "-c", "exit 20")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	p.cmd = command
	exited := make(chan struct{})
	p.onEvent = func(_ string, event string, _ ControlState) {
		if event == "exit" {
			close(exited)
		}
	}
	p.handleExit()
	select {
	case <-exited:
	default:
		t.Fatal("exit callback missing")
	}
	if p.exitCode != sessionTransferExitCode || !m.transferBlocked(p.key) {
		t.Fatal("dedicated exit did not preserve transfer guard")
	}
	if _, err := m.GetOrSpawnForKey(p.key); !errors.Is(err, ErrSessionTransferred) {
		t.Fatalf("exit 20 allowed restart: %v", err)
	}
	guard, _, _ := m.transfers.Get(p.key)
	if guard.Status.State != "status_unknown" {
		t.Fatal("event-free exit invented successful checkpoint")
	}
}

func TestManagedProcessExitNotification(t *testing.T) {
	for _, tc := range []struct {
		name    string
		busy    bool
		stopped bool
		notify  bool
	}{
		{name: "busy process", busy: true, notify: true},
		{name: "idle process"},
		{name: "gateway stop", busy: true, stopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, p, _ := newTakeoverTestProcess(t)
			router := NewNotificationRouter(m)
			t.Cleanup(router.Close)
			adapter := &stubIMAdapter{typ: "wechat"}
			router.SetAdapter(adapter)
			p.state.setAgentBusy(tc.busy)
			p.stoppedByGateway = tc.stopped
			p.autoRestart = false
			p.onEvent = router.HandleChordEvent
			p.handleExit()
			router.outbound.close()
			if got := adapter.lastMessage().text; strings.Contains(got, "exited unexpectedly") != tc.notify {
				t.Fatalf("exit notice=%q, want interruption=%v", got, tc.notify)
			}
			if p.State().Busy || m.transferBlocked(p.key) {
				t.Fatal("ordinary exit retained busy state or created a transfer")
			}
		})
	}
}

func TestSourceExitPreservesConfirmedTransfer(t *testing.T) {
	for _, before := range []string{"preparing", "draining", "saving", "save_failed", "saved", "released"} {
		t.Run(before, func(t *testing.T) {
			m, p, _ := newTakeoverTestProcess(t)
			record := takeoverTestRecord(before)
			if err := m.transfers.update(p.key, &record, ""); err != nil {
				t.Fatal(err)
			}
			p.transfer, p.state.Transfer = &record.Status, &record.Status
			var message string
			p.onEvent = func(_ string, event string, s ControlState) {
				if event == "exit" {
					message = (&NotificationRouter{}).formatExitNotification(s)
				}
			}
			p.handleExit()
			if err := m.transfers.Load(); err != nil {
				t.Fatal(err)
			}
			got, ok, err := m.transfers.Get(p.key)
			want := before
			if before == "preparing" || before == "draining" || before == "saving" {
				want = "status_unknown"
			}
			if !ok || err != nil || got.Status.State != want || !sameTransferIdentity(got.Status, record.Status) || got.Interrupted != (want == "status_unknown") {
				t.Fatalf("exit guard=%+v err=%v; want %s", got, err, want)
			}
			if strings.Contains(message, "State: status_unknown") != (want == "status_unknown") {
				t.Fatalf("unexpected notification for %s: %q", before, message)
			}
		})
	}
}

func takeoverRestoreBinary(t *testing.T, eventType, session, transfer, binding, workspace string) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake target uses a POSIX shell")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "fake-target")
	args := filepath.Join(dir, "args")
	payload, _ := json.Marshal(map[string]any{"type": eventType, "payload": map[string]any{"session_id": session, "transfer_id": transfer, "checkpoint_id": "checkpoint-1", "binding_instance_id": binding, "workspace": workspace, "runtime_id": "runtime-target", "session_epoch": 2, "paused_inputs": PausedInputs{Paused: true}}})
	script := "#!/bin/sh\nif [ \"$2\" = '--help' ]; then printf '%s\\n' '--gateway-managed --gateway-instance --gateway-transfer-id " + gatewayCheckpointFlag + "'; exit 0; fi\nprintf '%s\\n' \"$@\" > " + shellQuote(args) + "\nprintf '%s\\n' " + shellQuote(string(payload)) + "\n"
	if eventType == "ready_paused" && session == "session-1" && transfer == "transfer-1" && binding == "target-1" {
		script += "while IFS= read -r line; do\n" +
			"  case \"$line\" in *'\"type\":\"session_transfer_confirm\"'*) printf '{\"type\":\"session_transfer_confirmed\",\"payload\":%s}\\n' \"$line\";; esac\n" +
			"done\n"
	} else {
		script += "exit 1\n"
	}
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return binary, args
}

func TestReplaceOrdinarySessionRestoresPinAfterSynchronousSpawnFailure(t *testing.T) {
	for _, tc := range []struct {
		name, session, previous string
	}{
		{name: "resume", session: "session-2", previous: "session-1"},
		{name: "new session", previous: "session-1"},
		{name: "new session without a pin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := &config.Config{ChordPath: filepath.Join(dir, "missing-binary"), Workspaces: []config.Workspace{{ID: "test", Path: dir}}}
			m := newTestChordManager(cfg)
			m.pins = newSessionPinStore(t.TempDir())
			key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
			if tc.previous != "" {
				if err := m.pins.Set(key, tc.previous); err != nil {
					t.Fatal(err)
				}
			}
			p, previous, err := m.replaceOrdinarySession(key, tc.session, true)
			if err == nil || p != nil || !strings.Contains(err.Error(), "missing-binary") {
				t.Fatalf("spawn failure = (%v, %q, %v), want missing binary", p, previous, err)
			}
			if previous != tc.previous || m.pins.Get(key) != tc.previous || m.GetProcessForKey(key) != nil {
				t.Fatalf("failed change previous=%q pin=%q process=%v, want pin=%q", previous, m.pins.Get(key), m.GetProcessForKey(key), tc.previous)
			}
		})
	}
}

func TestReplaceOrdinarySessionReportsPinRollbackWriteFailure(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ChordPath: filepath.Join(dir, "missing-binary"), Workspaces: []config.Workspace{{ID: "test", Path: dir}}}
	m := newTestChordManager(cfg)
	m.pins = newSessionPinStore(t.TempDir())
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	if err := m.pins.Set(key, "session-1"); err != nil {
		t.Fatal(err)
	}
	rollbackErr := errors.New("pin disk unavailable")
	writes := 0
	original := m.pins.writer
	m.pins.writer = func(path string, data []byte, perm os.FileMode) error {
		writes++
		if writes > 1 {
			return rollbackErr
		}
		return original(path, data, perm)
	}
	p, previous, err := m.replaceOrdinarySession(key, "session-2", true)
	if p != nil || previous != "session-1" || err == nil || !strings.Contains(err.Error(), "missing-binary") || !errors.Is(err, rollbackErr) {
		t.Fatalf("rollback failure = (%v, %q, %v), want spawn and rollback errors", p, previous, err)
	}
	if writes != 2 || m.pins.Get(key) != "session-2" {
		t.Fatalf("writes=%d pin=%q", writes, m.pins.Get(key))
	}
}

func TestSessionPinRollbackPreservesNewerPin(t *testing.T) {
	m := newTestChordManager(testConfig())
	m.pins = newSessionPinStore(t.TempDir())
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	if err := m.pins.Set(key, "session-newer"); err != nil {
		t.Fatal(err)
	}
	m.pins.writer = func(string, []byte, os.FileMode) error {
		return errors.New("unexpected rollback write")
	}
	if err := m.rollbackSessionPin(key, "session-attempted", "session-previous"); err != nil {
		t.Fatalf("newer pin triggered rollback: %v", err)
	}
	if got := m.pins.Get(key); got != "session-newer" {
		t.Fatalf("pin=%q, want newer session", got)
	}
}

func TestOrdinaryBindingWorksWithoutTakeoverConfirmation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake headless uses a POSIX shell")
	}
	workspace := t.TempDir()
	binary := filepath.Join(t.TempDir(), "fake-headless")
	const script = `#!/bin/sh
if [ "$2" = '--help' ]; then
  printf '%s\n' '--gateway-managed --gateway-instance --gateway-transfer-id'
  exit 0
fi
for arg in "$@"; do
  case "$arg" in --gateway-*) exit 1;; esac
done
printf '%s\n' '{"type":"ready","seq":1,"payload":{"session_id":"session-1","runtime_id":"runtime-1","session_epoch":1}}'
while IFS= read -r line; do
  case "$line" in
    *'"type":"send"'*) printf '%s\n' '{"type":"input_result","seq":2,"payload":{"request_id":"input-1","status":"started"}}';;
  esac
done
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ChordPath: binary, Workspaces: []config.Workspace{{ID: "test", Path: workspace}}}
	m := newTestChordManager(cfg)
	t.Cleanup(func() { m.StopAll(time.Second) })
	if m.gatewayManagedSupported() {
		t.Fatal("binary without checkpoint support is eligible for takeover")
	}
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	p, err := m.GetOrSpawnForKey(key)
	if err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool { return p.State().SessionID == "session-1" }, "ordinary binding ready", procDiagnostics(p))
	if err := p.SendUserMessageWithRequestID("Start the request.", "input-1"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 5*time.Second, func() bool {
		result := p.State().LastInputResult
		return result != nil && result.RequestID == "input-1" && result.Status == inputStarted
	}, "ordinary input receipt", procDiagnostics(p))
}

func TestTransferredRestoreRequiresMatchingReadyPausedAndNeverFresh(t *testing.T) {
	cases := []struct {
		name, event, session, transfer, binding string
		good                                    bool
	}{
		{"matching", "ready_paused", "session-1", "transfer-1", "target-1", true},
		{"ordinary ready", "ready", "session-1", "transfer-1", "target-1", false},
		{"wrong session", "ready_paused", "other", "transfer-1", "target-1", false},
		{"wrong transfer", "ready_paused", "session-1", "other", "target-1", false},
		{"wrong instance", "ready_paused", "session-1", "transfer-1", "other", false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			workspace := t.TempDir()
			binary, argsFile := takeoverRestoreBinary(t, tt.event, tt.session, tt.transfer, tt.binding, workspace)
			cfg := &config.Config{ChordPath: binary, Workspaces: []config.Workspace{{ID: "test", Path: workspace}}}
			m := newTestChordManager(cfg)
			m.takeoverCLI = func(context.Context, string, takeoverRequest) (TransferStatus, error) {
				return TransferStatus{}, errors.New("coordinator not used by restore")
			}
			m.transfers = newSessionTransferStore(t.TempDir())
			m.pins = newSessionPinStore(t.TempDir())
			key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
			record := takeoverTestRecord("released")
			record.Direction = "incoming"
			record.Status.TargetKind = "gateway"
			record.Status.Workspace = cfg.Workspaces[0].Path
			if err := m.transfers.update(key, &record, ""); err != nil {
				t.Fatal(err)
			}
			// Wait for child stdout EOF explicitly so tests leave no read-loop callback behind.
			exited := make(chan struct{})
			m.onEvent = func(_ string, event string, _ ControlState) {
				if event == "exit" {
					close(exited)
				}
			}
			t.Cleanup(func() {
				m.StopAll(time.Second)
				select {
				case <-exited:
				case <-time.After(5 * time.Second):
					t.Error("target read loop did not exit")
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			p, err := m.restoreTransferredSession(ctx, key, record, nil)
			args, readErr := os.ReadFile(argsFile)
			if readErr != nil {
				t.Fatal(readErr)
			}
			requireContains(t, string(args), "--resume\nsession-1\n")
			requireContains(t, string(args), "--gateway-transfer-id\ntransfer-1\n")
			requireContains(t, string(args), "--gateway-checkpoint-id\ncheckpoint-1\n")
			if tt.good {
				if err != nil || p == nil || p.State().PausedInputs.Paused || m.transferBlocked(key) || m.pins.Get(key) != "session-1" {
					t.Fatalf("restore p=%v err=%v blocked=%v pin=%q", p, err, m.transferBlocked(key), m.pins.Get(key))
				}
			} else {
				if err == nil || p != nil || !m.transferBlocked(key) || m.pins.Get(key) != "" {
					t.Fatalf("invalid readiness bound target p=%v error=%v", p, err)
				}
				if _, spawnErr := m.GetOrSpawnForKey(key); !errors.Is(spawnErr, ErrSessionTransferred) {
					t.Fatalf("failed restore triggered fresh: %v", spawnErr)
				}
			}
		})
	}
}

// The barrier holds an already admitted stdin write so preparation must acquire
// the same command-order boundary before it can publish its ACK.
type takeoverBarrierWriter struct {
	captureWriteCloser
	entered chan struct{}
	release chan struct{}
}

func (w *takeoverBarrierWriter) Write(data []byte) (int, error) {
	if strings.Contains(string(data), `"type":"send"`) {
		close(w.entered)
		<-w.release
	}
	return w.captureWriteCloser.Write(data)
}

func TestTransferPreparationWaitsForExistingStdinWrite(t *testing.T) {
	m, p, _ := newTakeoverTestProcess(t)
	writer := &takeoverBarrierWriter{entered: make(chan struct{}), release: make(chan struct{})}
	p.stdin = writer
	sendDone := make(chan error, 1)
	go func() { sendDone <- p.SendUserMessage("instruction in pipe") }()
	<-writer.entered
	prepDone := make(chan struct{})
	go func() {
		p.processEnvelope(takeoverEnvelope(t, "session_transfer_preparing", takeoverTestRecord("preparing").Status))
		close(prepDone)
	}()
	close(writer.release)
	if err := <-sendDone; err != nil {
		t.Fatal(err)
	}
	<-prepDone
	commands := takeoverCommands(t, &writer.captureWriteCloser)
	if len(commands) != 2 || commands[0]["type"] != "send" || commands[1]["type"] != "session_transfer_prepared" || commands[1]["accepted"] != true {
		t.Fatalf("stdin cutoff order=%#v", commands)
	}
	if !m.transferBlocked(p.key) || len(p.pendingInputs) != 1 {
		t.Fatal("preparing discarded in-pipe input or omitted guard")
	}
}

func TestLateTransferExitCannotBlockReplacementBinding(t *testing.T) {
	m, old, _ := newTakeoverTestProcess(t)
	replacement := &ChordProcess{mgr: m, key: old.key, stdin: &captureWriteCloser{}, bindingInstanceID: "binding-new"}
	replacement.state.SessionID = "session-new"
	m.procs[old.key] = replacement
	old.exitCode = sessionTransferExitCode
	old.handleExit()
	if m.transferBlocked(old.key) || m.GetProcessForKey(old.key) != replacement {
		t.Fatal("old transfer exit poisoned current binding")
	}
	got, err := m.GetOrSpawnForKey(old.key)
	if err != nil || got != replacement {
		t.Fatalf("replacement unavailable after old exit: %v", err)
	}
}

func TestTransferExitGuardWriterFailureFailsClosed(t *testing.T) {
	m, p, _ := newTakeoverTestProcess(t)
	m.transfers.writer = func(string, []byte) error { return errors.New("disk unavailable") }
	p.exitCode = sessionTransferExitCode
	p.handleExit()
	if !m.transferBlocked(p.key) || p.State().LastTransportError == nil {
		t.Fatal("event-free exit with write failure allowed automatic recovery")
	}
	if _, err := m.GetOrSpawnForKey(p.key); !errors.Is(err, ErrSessionTransferred) {
		t.Fatalf("write failure reopened binding: %v", err)
	}
}

func TestTransferredTargetRetriesLostConfirmationAfterStatusRefresh(t *testing.T) {
	m, _, _ := newTakeoverTestProcess(t)
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	record := takeoverTestRecord("restoring")
	record.Direction, record.Status.TargetKind = "incoming", "gateway"
	if err := m.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	installIngressPausedTarget(m, key, record.Status)
	p := m.GetProcessForKey(key)
	ack := p.stdin
	var confirms int
	p.stdin = ingressTakeoverTargetWriter(func(data []byte) (int, error) {
		if strings.Contains(string(data), transferConfirmCommand) {
			confirms++
			if confirms == 1 {
				return len(data), nil // target activated but its receipt was lost
			}
			return ack.Write(data)
		}
		go p.processEnvelope(&HeadlessEnvelope{Type: "status_response", Payload: json.RawMessage(`{"session_id":"session-1","paused_inputs":{"paused":false}}`)})
		return len(data), nil
	})
	wait, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	if _, err := m.restoreTransferredSession(wait, key, record, nil); !errors.Is(err, context.DeadlineExceeded) || confirms != 1 || !m.transferBlocked(key) {
		t.Fatalf("lost confirmation: writes=%d err=%v", confirms, err)
	}
	retry, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	snapshot, err := p.WaitStatus(retry)
	if err != nil || snapshot.PausedInputs == nil || snapshot.PausedInputs.Paused {
		t.Fatalf("status did not observe target activation: inputs=%+v err=%v", snapshot.PausedInputs, err)
	}
	if got, err := m.restoreTransferredSession(retry, key, record, nil); err != nil || got != p || confirms != 2 || m.transferBlocked(key) {
		t.Fatalf("same target did not confirm on retry: writes=%d err=%v", confirms, err)
	}
}

func TestTransferredReadyTargetPinFailureCanRetrySameProcess(t *testing.T) {
	workspace := t.TempDir()
	binary, _ := takeoverRestoreBinary(t, "ready_paused", "session-1", "transfer-1", "target-1", workspace)
	cfg := &config.Config{ChordPath: binary, Workspaces: []config.Workspace{{ID: "test", Path: workspace}}}
	m := newTestChordManager(cfg)
	m.takeoverCLI = func(context.Context, string, takeoverRequest) (TransferStatus, error) {
		return TransferStatus{}, errors.New("coordinator not used by restore")
	}
	m.transfers = newSessionTransferStore(t.TempDir())
	m.pins = newSessionPinStore(t.TempDir())
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	record := takeoverTestRecord("released")
	record.Direction = "incoming"
	record.Status.TargetKind = "gateway"
	record.Status.Workspace = cfg.Workspaces[0].Path
	if err := m.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	m.onEvent = func(_ string, event string, _ ControlState) {
		if event == "exit" {
			close(exited)
		}
	}
	t.Cleanup(func() {
		m.StopAll(time.Second)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			t.Error("read loop did not exit")
		}
	})
	originalWriter := m.pins.writer
	m.pins.writer = func(string, []byte, os.FileMode) error { return errors.New("pin disk unavailable") }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if p, err := m.restoreTransferredSession(ctx, key, record, nil); err == nil || p != nil {
		t.Fatalf("pin failure accepted p=%v error=%v", p, err)
	}
	existing := m.GetProcessForKey(key)
	if existing == nil || !existing.Alive() || !m.transferBlocked(key) {
		t.Fatal("pin failure lost paused target or reopened guard")
	}
	if err := existing.SendUserMessage("late instruction"); !errors.Is(err, ErrSessionTransferred) {
		t.Fatalf("pin failure admitted input: %v", err)
	}
	m.pins.writer = originalWriter
	p, err := m.restoreTransferredSession(ctx, key, record, nil)
	if err != nil || p != existing || m.transferBlocked(key) || m.pins.Get(key) != "session-1" {
		t.Fatalf("retry spawned new target or failed to publish existing target: %v", err)
	}
}

func TestActivatedTransferReconfirmsAfterRestart(t *testing.T) {
	workspace := t.TempDir()
	binary, argsPath := takeoverRestoreBinary(t, "ready_paused", "session-1", "transfer-1", "target-1", workspace)
	cfg := &config.Config{ChordPath: binary, Workspaces: []config.Workspace{{ID: "test", Path: workspace}}}
	transferDir, pinDir := t.TempDir(), t.TempDir()
	newManager := func() *ChordManager {
		m := newTestChordManager(cfg)
		m.takeoverCLI = func(context.Context, string, takeoverRequest) (TransferStatus, error) {
			t.Error("restore queried the source")
			return TransferStatus{}, errors.New("unexpected source query")
		}
		m.transfers, m.pins = newSessionTransferStore(transferDir), newSessionPinStore(pinDir)
		if err := errors.Join(m.transfers.Load(), m.pins.Load()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.StopAll(time.Second) })
		return m
	}
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	m := newManager()
	record := takeoverTestRecord("released")
	record.Direction, record.Status.TargetKind, record.Status.Workspace = "incoming", "gateway", workspace
	if err := m.transfers.update(key, &record, ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first, err := m.restoreTransferredSession(ctx, key, record, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.StopAll(time.Second)
	select {
	case <-first.waitDone:
	case <-ctx.Done():
		t.Fatal("first runtime did not exit")
	}

	m = newManager()
	current, ok, err := m.transfers.Get(key)
	if err != nil || !ok || !m.matchesActivatedPin(key, current) || m.transferBlocked(key) {
		t.Fatalf("reloaded confirmed transfer=%+v error=%v", current, err)
	}
	second, err := m.GetOrSpawnForKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if first == second || second.State().PausedInputs.Paused || second.transferActive() {
		t.Fatal("restarted binding did not complete its own confirmation")
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	requireContains(t, string(args), "--gateway-checkpoint-id\ncheckpoint-1\n")
	if err := second.SendUserMessage("continue the task"); err != nil {
		t.Fatal(err)
	}
	outgoing := TransferStatus{BindingInstanceID: "target-1", TransferID: "next-transfer", SessionID: "session-1",
		SourceRuntimeID: "runtime-target", SourceSessionEpoch: 2, Workspace: workspace, TargetKind: "tui", TargetInstanceID: "next-target"}
	second.processEnvelope(takeoverEnvelope(t, "session_transfer_preparing", outgoing))
	replaced, _, err := m.transfers.Get(key)
	if err != nil || replaced.Direction != "outgoing" || replaced.Status.TransferID != outgoing.TransferID || !m.transferBlocked(key) {
		t.Fatalf("next transfer did not replace the confirmation: %+v error=%v", replaced, err)
	}
}

func TestActivatedTransferWithMissingPinFailsClosed(t *testing.T) {
	workspace := t.TempDir()
	binary, argsPath := takeoverRestoreBinary(t, "ready_paused", "session-1", "transfer-1", "target-1", workspace)
	cfg := &config.Config{ChordPath: binary, Workspaces: []config.Workspace{{ID: "test", Path: workspace}}}
	key := (processKey{workspaceID: "test", imType: "wechat", chatID: "chat"}).String()
	for _, tc := range []struct {
		name      string
		pin       string
		corrupted bool
	}{
		{name: "missing"},
		{name: "mismatched", pin: "session-other"},
		{name: "corrupted", corrupted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Remove(argsPath); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			stateDir := t.TempDir()
			record := takeoverTestRecord("released")
			record.Direction, record.Status.TargetKind = "incoming", "gateway"
			record.Status.State, record.Status.Workspace = transferStateActivated, workspace
			record.BindingInstanceID = record.Status.TargetInstanceID
			transfers := newSessionTransferStore(stateDir)
			if err := transfers.update(key, &record, ""); err != nil {
				t.Fatal(err)
			}
			pins := newSessionPinStore(stateDir)
			if tc.pin != "" {
				if err := pins.Set(pinKeyForBinding(key), tc.pin); err != nil {
					t.Fatal(err)
				}
			}
			if tc.corrupted {
				if err := os.WriteFile(pins.path, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			m := NewChordManager(cfg, &config.Paths{StateDir: stateDir})
			t.Cleanup(func() { m.StopAll(time.Second) })
			if p, err := m.GetOrSpawnForKey(key); p != nil || !errors.Is(err, ErrSessionTransferred) {
				t.Fatalf("automatic recovery = (%v, %v), want transfer guard", p, err)
			}
			stored, ok, err := m.transfers.Get(key)
			if err != nil || !ok || !stored.activated() {
				t.Fatalf("activated transfer was not retained: record=%+v present=%t error=%v", stored, ok, err)
			}
			if got := m.pins.Get(pinKeyForBinding(key)); got != tc.pin {
				t.Fatalf("session pin changed to %q, want %q", got, tc.pin)
			}
			if _, err := os.Stat(argsPath); !os.IsNotExist(err) {
				t.Fatalf("automatic recovery spawned Chord: stat args error=%v", err)
			}
		})
	}
}

func TestTakeoverDiagnosticMergePreservesEvidence(t *testing.T) {
	previous := takeoverTestRecord("draining").Status
	previous.TargetKind = "gateway"
	previous.PendingInputs = 2
	previous.Blockers = []TransferBlocker{{OwnerTaskID: "main", Type: "llm", Description: "execution is still running"}}
	previous.BlockerCount = 1
	previous.CheckpointID = "checkpoint-1"
	previous.RecoverableAction = "status"
	observed := TransferStatus{
		TransferID: previous.TransferID,
		SessionID:  previous.SessionID,
		Workspace:  previous.Workspace,
		State:      "status_unknown",
		ErrorCode:  "status_unknown",
		Message:    "session directory is unavailable",
	}
	merged, ok := normalizeTakeoverStatus(previous, observed)
	if !ok {
		t.Fatal("status_unknown diagnostic was not matched")
	}
	if merged.State != "status_unknown" || merged.ErrorCode != "status_unknown" || merged.Message != observed.Message ||
		merged.TransferID != previous.TransferID || merged.SessionID != previous.SessionID || merged.Workspace != previous.Workspace ||
		merged.SourceRuntimeID != previous.SourceRuntimeID || merged.SourceSessionEpoch != previous.SourceSessionEpoch ||
		merged.BindingInstanceID != previous.BindingInstanceID || merged.TargetKind != previous.TargetKind || merged.TargetInstanceID != previous.TargetInstanceID ||
		merged.PendingInputs != previous.PendingInputs || merged.BlockerCount != previous.BlockerCount || len(merged.Blockers) != 1 || merged.Blockers[0] != previous.Blockers[0] ||
		merged.CheckpointID != previous.CheckpointID || merged.RecoverableAction != previous.RecoverableAction {
		t.Fatalf("status_unknown merge lost recorded evidence: %+v", merged)
	}
	observed.RecoverableAction = "retry"
	merged, ok = mergeTakeoverDiagnosticStatus(previous, observed)
	if !ok || merged.RecoverableAction != "retry" {
		t.Fatalf("diagnostic recoverable action = %+v, ok=%v", merged, ok)
	}
}

func TestTakeoverDiagnosticMergeRejectsIdentityConflicts(t *testing.T) {
	previous := takeoverTestRecord("draining").Status
	previous.TargetKind = "gateway"
	base := TransferStatus{
		TransferID: previous.TransferID,
		SessionID:  previous.SessionID,
		Workspace:  previous.Workspace,
		State:      "status_unknown",
	}
	for _, tc := range []struct {
		name   string
		mutate func(*TransferStatus)
	}{
		{name: "transfer id", mutate: func(s *TransferStatus) { s.TransferID = "other-transfer" }},
		{name: "session id", mutate: func(s *TransferStatus) { s.SessionID = "other-session" }},
		{name: "workspace", mutate: func(s *TransferStatus) { s.Workspace = "/other-workspace" }},
		{name: "source runtime", mutate: func(s *TransferStatus) { s.SourceRuntimeID = "other-runtime" }},
		{name: "source epoch", mutate: func(s *TransferStatus) { s.SourceSessionEpoch = 9 }},
		{name: "binding instance", mutate: func(s *TransferStatus) { s.BindingInstanceID = "other-binding" }},
		{name: "target kind", mutate: func(s *TransferStatus) { s.TargetKind = "tui" }},
		{name: "target instance", mutate: func(s *TransferStatus) { s.TargetInstanceID = "other-target" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := base
			tc.mutate(&observed)
			if _, ok := mergeTakeoverDiagnosticStatus(previous, observed); ok {
				t.Fatalf("conflicting diagnostic merged: %+v", observed)
			}
			if _, ok := normalizeTakeoverStatus(previous, observed); ok {
				t.Fatalf("conflicting diagnostic normalized: %+v", observed)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		mutate func(*TransferStatus)
	}{
		{name: "missing previous transfer", mutate: func(s *TransferStatus) { s.TransferID = "" }},
		{name: "missing previous session", mutate: func(s *TransferStatus) { s.SessionID = "" }},
		{name: "missing previous workspace", mutate: func(s *TransferStatus) { s.Workspace = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := previous
			tc.mutate(&prior)
			if _, ok := mergeTakeoverDiagnosticStatus(prior, base); ok {
				t.Fatalf("incomplete previous status merged: %+v", prior)
			}
		})
	}
	nonDiagnostic := base
	nonDiagnostic.State = "draining"
	if _, ok := mergeTakeoverDiagnosticStatus(previous, nonDiagnostic); ok {
		t.Fatalf("non-diagnostic status merged: %+v", nonDiagnostic)
	}
}

func TestTakeoverStatusMatchesBeforeSourceIdentity(t *testing.T) {
	previous := takeoverTestRecord("draining").Status
	previous.TargetKind = "gateway"
	previous.SourceRuntimeID = ""
	previous.SourceSessionEpoch = 0
	observed := previous
	observed.SourceRuntimeID = "runtime-source"
	observed.SourceSessionEpoch = 7
	if !matchesTakeoverStatusBeforeSourceIdentity(previous, observed) {
		t.Fatal("matching pre-identity status was rejected")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*TransferStatus)
	}{
		{name: "transfer id", mutate: func(s *TransferStatus) { s.TransferID = "other-transfer" }},
		{name: "session id", mutate: func(s *TransferStatus) { s.SessionID = "other-session" }},
		{name: "workspace", mutate: func(s *TransferStatus) { s.Workspace = "/other-workspace" }},
		{name: "target kind", mutate: func(s *TransferStatus) { s.TargetKind = "tui" }},
		{name: "target instance", mutate: func(s *TransferStatus) { s.TargetInstanceID = "other-target" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := observed
			tc.mutate(&got)
			if matchesTakeoverStatusBeforeSourceIdentity(previous, got) {
				t.Fatalf("mismatched status matched: %+v", got)
			}
		})
	}
	withSource := previous
	withSource.SourceRuntimeID = "runtime-source"
	if matchesTakeoverStatusBeforeSourceIdentity(withSource, observed) {
		t.Fatal("status with recorded source identity was matched by fallback")
	}
}

func TestRestoredReadyDistinguishesZeroEpochFromMissingEpoch(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "zero"}[present], func(t *testing.T) {
			_, p, _ := newTakeoverTestProcess(t)
			p.restoringTransferID = "transfer-1"
			p.expectedCheckpointID = "checkpoint-1"
			p.readySignal = make(chan struct{})
			payload := map[string]any{"session_id": "session-1", "transfer_id": "transfer-1", "checkpoint_id": p.expectedCheckpointID, "binding_instance_id": p.bindingInstanceID, "runtime_id": "runtime-target", "workspace": "/workspace", "paused_inputs": PausedInputs{Paused: true}}
			if present {
				payload["session_epoch"] = uint64(0)
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			p.processEnvelope(&HeadlessEnvelope{Type: "ready_paused", Payload: raw})
			select {
			case <-p.readySignal:
				if !present {
					t.Fatal("missing epoch accepted")
				}
			default:
				if present {
					t.Fatal("explicit zero epoch rejected")
				}
			}
		})
	}
}
