package gateway

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIdleNotificationSuppressedAfterVisibleCompletion(t *testing.T) {
	tests := []struct {
		name       string
		eventType  string
		state      ControlState
		completion string
	}{
		{
			name:       "assistant message",
			eventType:  "assistant_message",
			state:      ControlState{LastAssistantText: "The task is complete."},
			completion: "The task is complete.",
		},
		{
			name:       "done completion",
			eventType:  "done_completion",
			state:      ControlState{LastNotification: &NotificationPayload{Message: "The task is complete."}},
			completion: "The task is complete.",
		},
		{
			name:       "subagent report",
			eventType:  "agent_done",
			state:      ControlState{LastAgentDone: &AgentDonePayload{AgentID: "agent-1", TaskID: "task-1", AgentType: "reviewer", Summary: "Complete"}},
			completion: "reviewer · task-1 completed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := &stubIMAdapter{typ: "wechat"}
			r := &NotificationRouter{adapter: sender, outbound: newOutboundDispatcher()}
			key := (processKey{workspaceID: "workspace", imType: "wechat", chatID: "chat"}).String()
			tt.state.SessionID = "session"

			r.HandleChordEvent(key, tt.eventType, tt.state)
			r.HandleChordEvent(key, "idle", ControlState{
				SessionID:   "session",
				LastOutcome: "completed",
			})
			r.Close()

			messages := sender.sentMessages()
			if len(messages) != 1 {
				t.Fatalf("messages = %#v, want one visible completion without idle notice", messages)
			}
			if !strings.Contains(messages[0].text, tt.completion) {
				t.Fatalf("completion = %#v, want %q", messages[0], tt.completion)
			}
		})
	}
}

func TestIdleNotificationRetainedWhenCompletionDeliveryFails(t *testing.T) {
	sender := &stubIMAdapter{
		typ: "wechat",
		sendFunc: func(_, text string) error {
			if strings.Contains(text, "The task is complete.") {
				return errors.New("delivery failed")
			}
			return nil
		},
	}
	r := &NotificationRouter{adapter: sender, outbound: newOutboundDispatcher()}
	key := (processKey{workspaceID: "workspace", imType: "wechat", chatID: "chat"}).String()
	state := ControlState{
		SessionID:         "session",
		LastAssistantText: "The task is complete.",
	}

	r.HandleChordEvent(key, "assistant_message", state)
	r.HandleChordEvent(key, "idle", ControlState{
		SessionID:   "session",
		LastOutcome: "completed",
	})
	r.Close()

	messages := sender.sentMessages()
	if len(messages) != 2 {
		t.Fatalf("messages = %#v, want failed completion attempt plus idle fallback", messages)
	}
	if !strings.Contains(messages[0].text, "The task is complete.") {
		t.Fatalf("first message = %#v, want failed completion attempt", messages[0])
	}
	if !strings.Contains(messages[1].text, "Ready for input") {
		t.Fatalf("second message = %#v, want idle fallback", messages[1])
	}
}

func TestFailedCompletionDoesNotClearEarlierDeliveredCompletion(t *testing.T) {
	sender := &stubIMAdapter{
		typ: "wechat",
		sendFunc: func(_, text string) error {
			if strings.Contains(text, "Second report.") {
				return errors.New("delivery failed")
			}
			return nil
		},
	}
	r := &NotificationRouter{adapter: sender, outbound: newOutboundDispatcher()}
	key := (processKey{workspaceID: "workspace", imType: "wechat", chatID: "chat"}).String()
	r.HandleChordEvent(key, "assistant_message", ControlState{
		SessionID:         "session",
		LastAssistantText: "First report.",
	})
	r.HandleChordEvent(key, "done_completion", ControlState{
		SessionID:        "session",
		LastNotification: &NotificationPayload{Message: "Second report."},
	})
	r.HandleChordEvent(key, "idle", ControlState{
		SessionID:   "session",
		LastOutcome: "completed",
	})
	r.Close()

	messages := sender.sentMessages()
	if len(messages) != 2 || !strings.Contains(messages[0].text, "First report.") || !strings.Contains(messages[1].text, "Second report.") {
		t.Fatalf("messages = %#v, want successful report and failed second report without idle duplication", messages)
	}
}

func TestIdleNotificationRemainsForNonFinalOutputAndOutstandingWork(t *testing.T) {
	tests := []struct {
		name       string
		completion ControlState
		idle       ControlState
		want       string
	}{
		{
			name:       "assistant message with tool calls",
			completion: ControlState{LastAssistantText: "I will check that.", LastAssistantToolCalls: 1},
			idle:       ControlState{LastOutcome: "completed"},
			want:       "Ready for input",
		},
		{
			name:       "background jobs still running",
			completion: ControlState{LastAssistantText: "The task is complete."},
			idle:       ControlState{LastOutcome: "completed", RunningJobs: 1},
			want:       "background jobs still running: 1",
		},
		{
			name:       "local shell still running",
			completion: ControlState{LastAssistantText: "The task is complete."},
			idle:       ControlState{LastOutcome: "completed", PendingLocalShells: 1},
			want:       "local shell commands still running: 1",
		},
		{
			name:       "cancelled turn",
			completion: ControlState{LastAssistantText: "Partial output."},
			idle:       ControlState{LastOutcome: "cancelled"},
			want:       "Ready for input",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := &stubIMAdapter{typ: "wechat"}
			r := &NotificationRouter{adapter: sender, outbound: newOutboundDispatcher()}
			key := (processKey{workspaceID: "workspace", imType: "wechat", chatID: "chat"}).String()
			tt.completion.SessionID = "session"
			tt.idle.SessionID = "session"

			r.HandleChordEvent(key, "assistant_message", tt.completion)
			r.HandleChordEvent(key, "idle", tt.idle)
			r.Close()

			messages := sender.sentMessages()
			if len(messages) != 2 {
				t.Fatalf("messages = %#v, want completion plus idle status", messages)
			}
			if !strings.Contains(messages[1].text, tt.want) {
				t.Fatalf("idle message = %#v, want %q", messages[1], tt.want)
			}
		})
	}
}

func TestNewActivityInvalidatesQueuedCompletionBeforeIdle(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	sender := &stubIMAdapter{
		typ: "wechat",
		sendFunc: func(_, text string) error {
			if strings.Contains(text, "The task is complete.") {
				close(started)
				<-release
			}
			return nil
		},
	}
	r := &NotificationRouter{adapter: sender, outbound: newOutboundDispatcher()}
	key := (processKey{workspaceID: "workspace", imType: "wechat", chatID: "chat"}).String()
	r.HandleChordEvent(key, "assistant_message", ControlState{
		SessionID:         "session",
		LastAssistantText: "The task is complete.",
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("completion send did not start")
	}
	r.HandleChordEvent(key, "activity", ControlState{SessionID: "session"})
	r.HandleChordEvent(key, "idle", ControlState{SessionID: "session", LastOutcome: "completed"})
	close(release)
	r.Close()

	messages := sender.sentMessages()
	if len(messages) != 2 || !strings.Contains(messages[1].text, "Ready for input") {
		t.Fatalf("messages = %#v, want idle status after new activity", messages)
	}
}

func TestSilentIdleClearsDeliveredCompletion(t *testing.T) {
	sender := &stubIMAdapter{typ: "wechat"}
	r := &NotificationRouter{adapter: sender, outbound: newOutboundDispatcher()}
	key := (processKey{workspaceID: "workspace", imType: "wechat", chatID: "chat"}).String()
	r.HandleChordEvent(key, "assistant_message", ControlState{
		SessionID:         "session",
		LastAssistantText: "The task is complete.",
	})
	r.HandleChordEvent(key, "idle", ControlState{
		SessionID:                "session",
		LastOutcome:              "completed",
		SuppressUserNotification: true,
	})
	r.HandleChordEvent(key, "idle", ControlState{SessionID: "session", LastOutcome: "completed"})
	r.Close()

	messages := sender.sentMessages()
	if len(messages) != 2 || !strings.Contains(messages[1].text, "Ready for input") {
		t.Fatalf("messages = %#v, want completion plus idle status after the silent idle consumed it", messages)
	}
}
