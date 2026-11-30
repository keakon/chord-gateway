// Package main defines the gateway ControlState and event types.
package gateway

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"
)

// ControlState is the aggregated state of a chord headless process,
// maintained by the gateway from stdout event stream.
type ControlState struct {
	InputQueue                 *InputQueue                    `json:"input_queue,omitempty"`
	MCP                        *MCPStatusSnapshot             `json:"mcp,omitempty"`
	WorkflowRuns               map[string]WorkflowRunProgress `json:"workflow_runs,omitempty"`
	WorkflowRunOrder           []string                       `json:"-"`
	WorkflowRunsOmitted        int                            `json:"-"`
	WorkflowRunsOmittedUnknown bool                           `json:"-"`
	workflowRunEventOrder      []string                       // Copy-on-write so read-only state snapshots can share it.
	BindingInstanceID          string                         `json:"-"`
	Transfer                   *TransferStatus                `json:"-"`
	SessionID                  string                         `json:"session_id"`
	Busy                       bool                           `json:"busy"`
	RunningJobs                int                            `json:"running_jobs"`
	Phase                      string                         `json:"phase"`
	PhaseDetail                string                         `json:"phase_detail"`
	CurrentRole                string                         `json:"current_role,omitempty"`
	PausedInputs               *PausedInputs                  `json:"paused_inputs,omitempty"`
	// SuppressUserNotification applies only to the most recent idle event. It
	// does not change the idle state transition; the router uses it to skip a
	// user-facing completion reminder for configuration-only quiescence.
	SuppressUserNotification bool                   `json:"-"`
	LastError                string                 `json:"last_error"`
	LastTransportError       *TransportErrorPayload `json:"-"`
	LastOutcome              string                 `json:"last_outcome"` // "completed" / "cancelled" / "error" / ""
	UpdatedAt                string                 `json:"updated_at"`
	// LastEnvelopeSeq is the highest seq observed on state-carrying envelopes
	// (pushes and status_response). chord versions pushed state in seq order,
	// but a status_response snapshot is copied on its command path and can
	// arrive after a newer push; a snapshot older than this marker is dropped
	// instead of rolling the aggregated state back.
	LastEnvelopeSeq   uint64              `json:"-"`
	LastInputResult   *InputResultPayload `json:"-"`
	UnconfirmedInputs int                 `json:"-"`
	// Workdir tracks the checkout the agent runs in. Generation lets a client
	// discard snapshots taken before a mid-session worktree switch, which the
	// workdir_changed event announces.
	Workdir              WorkdirSnapshot `json:"-"`
	QuestionBindingID    string          `json:"-"` // binding used for question history pagination
	QuestionsNextAfterID string          `json:"-"` // empty means the last page

	// Pending interactions
	PendingConfirm *ConfirmPayload             `json:"pending_confirm,omitempty"`
	Questions      map[string]*QuestionPayload `json:"questions,omitempty"`
	PendingHandoff *HandoffPayload             `json:"pending_handoff,omitempty"`
	ExpiredConfirm *ConfirmPayload             `json:"-"`
	ExpiredHandoff *HandoffPayload             `json:"-"`

	// LastConfirmResolved is the most recent confirm_resolved event, used to
	// retire a delivered confirmation card once the runtime settles the wait
	// without an answer (auto-deny timeout or early cancellation).
	LastConfirmResolved *ConfirmResolutionPayload `json:"-"`

	LastToolAskPolicyDenied *ToolAskPolicyDeniedPayload `json:"-"`

	LastQuestion *QuestionPayload `json:"-"`

	// Todos from chord process
	Todos []TodoItem `json:"todos,omitempty"`

	LastAssistantText          string               `json:"-"` // last completed assistant message
	LastAssistantToolCalls     int                  `json:"-"` // tool calls executed in the last turn
	LastAssistantAgentID       string               `json:"-"`
	LastAssistantTaskID        string               `json:"-"`
	LastAssistantAgentType     string               `json:"-"`
	LastAssistantParentAgentID string               `json:"-"`
	LastAgentStarted           *AgentStartedPayload `json:"-"`
	LastAgentNotify            *AgentNotifyPayload  `json:"-"`
	LastAgentDone              *AgentDonePayload    `json:"-"`
	LastLocalShell             *LocalShellPayload   `json:"-"`
	// LastBackgroundResult carries a finished background job's durable result.
	// chord headless has no other channel for it (by the time the job finishes
	// the turn is usually idle, so no later assistant_message summarizes it),
	// so the gateway pushes it as a chat message instead of keeping it
	// state-only.
	LastBackgroundResult *BackgroundResultPayload `json:"-"`
	// LastContextNotice carries a durable context-pressure warning, which also
	// has no other headless channel, so it is pushed as a chat message.
	LastContextNotice *ContextNoticePayload `json:"-"`

	// For long-running reminders.
	InternalEventsSinceLastPush int       `json:"-"`
	LastPushAt                  time.Time `json:"-"`
	InfoMessage                 string    `json:"-"` // from info event
	ToastMessage                string    `json:"-"` // from toast event
	ToastLevel                  string    `json:"-"` // from toast event
	// Last notification emitted by chord headless for guaranteed user-facing alerts.
	LastNotification *NotificationPayload `json:"-"`
	// LastQuestionResolved is the most recent question_resolved event, used to
	// format the close notification without re-deriving the reason.
	LastQuestionResolved *QuestionPayload `json:"-"`
	// LastCompaction is the most recent compaction_status terminal outcome
	// forwarded by chord headless. Progress events are filtered headless-side;
	// the gateway only ever sees started and terminal outcomes, and never
	// turns them into chat messages.
	LastCompaction *CompactionStatusPayload `json:"-"`

	// Turn progress summary. The live counters accumulate while a turn runs;
	// the idle transition snapshots them into the Last* fields the completion
	// notification reports, so a later idle that produced no work cannot
	// resurface the previous turn's numbers.
	TurnStartedAt     time.Time     `json:"-"`
	TurnToolCalls     int           `json:"-"`
	TurnRetries       int           `json:"-"`
	LastTurnDuration  time.Duration `json:"-"`
	LastTurnToolCalls int           `json:"-"`
	LastTurnRetries   int           `json:"-"`

	// Shell commands run independently of agent turns. Busy includes both
	// sources; agentBusy retains the Core state while shell results are pending.
	agentBusy           bool      `json:"-"`
	PendingLocalShells  int       `json:"-"`
	LocalShellStartedAt time.Time `json:"-"`
}

// CompactionStatusPayload is the compaction_status envelope payload.
// Status is one of started|succeeded|skipped|failed|cancelled; trigger is
// manual|usage_driven|length_recovery|oversize_driven|model_driven|model_downshift.
// PlanID correlates a terminal outcome with the started that produced it.
// Synthetic marks lifecycle events of a plan that never occupied the
// compaction slot (the chord-side synchronous interval/cooldown skip): a
// single-slot consumer must not let a synthetic pair overwrite the state of a
// compaction that is still running.
type CompactionStatusPayload struct {
	Status    string `json:"status"`
	Trigger   string `json:"trigger"`
	Reason    string `json:"reason,omitempty"`
	PlanID    string `json:"plan_id,omitempty"`
	Synthetic bool   `json:"synthetic,omitempty"`
}

// Confirm resolution outcomes, mirroring chord's confirm_resolved event.
const (
	ConfirmOutcomeApproved  = "approved"
	ConfirmOutcomeDenied    = "denied"
	ConfirmOutcomeTimeout   = "timeout"
	ConfirmOutcomeCancelled = "cancelled"
)

func validConfirmOutcome(outcome string) bool {
	switch outcome {
	case ConfirmOutcomeApproved, ConfirmOutcomeDenied, ConfirmOutcomeTimeout, ConfirmOutcomeCancelled:
		return true
	default:
		return false
	}
}

// ConfirmResolutionPayload is the confirm_resolved event payload.
type ConfirmResolutionPayload struct {
	RequestID string `json:"request_id"`
	ToolName  string `json:"tool_name"`
	AgentID   string `json:"agent_id"`
	Outcome   string `json:"outcome"`
}

// ConfirmRuleItem is one rule Chord offers to record alongside an approval.
// Chord sends these so an approver can allow a class of work once instead of
// re-approving every identical call.
type ConfirmRuleItem struct {
	Tool    string `json:"tool,omitempty"`
	Pattern string `json:"pattern"`
}

// ConfirmPayload is the confirm_request event payload.
//
// Chord sends far more than the gateway used to decode; every field below is
// present on the wire today. The rule fields are what make "allow and remember"
// reachable over IM: without them the only available action is bare approval,
// and each subsequent identical tool call asks again.
type ConfirmPayload struct {
	ToolName      string   `json:"tool_name"`
	ArgsJSON      string   `json:"args_json"`
	RequestID     string   `json:"request_id"`
	NeedsApproval []string `json:"needs_approval,omitempty"`
	DoneReport    string   `json:"done_report,omitempty"`
	DoneReason    string   `json:"done_reason,omitempty"`

	TimeoutMS      int64    `json:"timeout_ms,omitempty"`
	AlreadyAllowed []string `json:"already_allowed,omitempty"`
	AgentID        string   `json:"agent_id,omitempty"`
	// Rules are the patterns Chord would accept verbatim in rule_pattern /
	// rule_items when recording an approval.
	NeedsApprovalRules      []string          `json:"needs_approval_rules,omitempty"`
	AlreadyAllowedRules     []string          `json:"already_allowed_rules,omitempty"`
	NeedsApprovalRuleItems  []ConfirmRuleItem `json:"needs_approval_rule_items,omitempty"`
	AlreadyAllowedRuleItems []ConfirmRuleItem `json:"already_allowed_rule_items,omitempty"`
}

// RuleCandidates returns the rule items worth recording for an approval.
// Chord sends the items attached to the request it is resolving, so the approved
// rules are the ones that actually caused this prompt.
func (p *ConfirmPayload) RuleCandidates() []ConfirmRuleItem {
	if p == nil {
		return nil
	}
	if len(p.NeedsApprovalRuleItems) > 0 {
		return p.NeedsApprovalRuleItems
	}
	rules := p.NeedsApprovalRules
	if len(rules) == 0 {
		return nil
	}
	items := make([]ConfirmRuleItem, 0, len(rules))
	for _, pattern := range rules {
		if strings.TrimSpace(pattern) == "" {
			continue
		}
		items = append(items, ConfirmRuleItem{Pattern: pattern})
	}
	return items
}

// QuestionPayload is the question_request event payload.
type QuestionPayload struct {
	BindingID       string   `json:"binding_id"`
	OptionIDs       []string `json:"option_ids"`
	Version         uint64   `json:"version"`
	TaskID          string   `json:"task_id"`
	ScopeID         string   `json:"request_scope_id"`
	ResponsePolicy  string   `json:"response_policy"`
	DefaultOptionID string   `json:"default_option_id,omitempty"`
	Timer           string   `json:"timer"`
	Outcome         string   `json:"reason,omitempty"`
	ResultID        string   `json:"result_id,omitempty"`
	Selected        []string `json:"selected,omitempty"`
	SelectedIDs     []string `json:"selected_ids,omitempty"`

	ToolName       string            `json:"tool_name"`
	Header         string            `json:"header,omitempty"`
	Question       string            `json:"question"`
	Options        []string          `json:"options"`
	OptionDetails  []string          `json:"option_details,omitempty"`
	Multiple       bool              `json:"multiple"`
	RequestID      string            `json:"request_id"`
	Deadline       *time.Time        `json:"deadline,omitempty"`
	RevisionResult *QuestionRevision `json:"revision_result,omitempty"`
}

// Question resolved reasons mirror the Chord headless terminal outcomes.
// Historical answers append revisions without changing these outcomes.
const (
	QuestionResolvedDefaulted  = "defaulted"
	QuestionResolvedAnswered   = "answered"
	QuestionResolvedNoResponse = "no_response"
	QuestionResolvedSuperseded = "superseded"
	QuestionResolvedCancelled  = "cancelled"
	QuestionResolvedError      = "error"
)

// HandoffPayload is the handoff_request event payload.
type HandoffPayload struct {
	RequestID string               `json:"request_id"`
	PlanPath  string               `json:"plan_path"`
	PlanText  string               `json:"plan_text,omitempty"`
	PlanError string               `json:"plan_error,omitempty"`
	Agents    []HandoffAgentOption `json:"agents"`
}

// HandoffAgentOption describes one selectable execution agent and its model pools.
type HandoffAgentOption struct {
	Name             string   `json:"name"`
	Default          bool     `json:"default"`
	ModelPools       []string `json:"model_pools,omitempty"`
	CurrentModelPool string   `json:"current_model_pool,omitempty"`
}

// notificationReasonUserInputRequired is the reason chord reports when the
// agent is blocked on the user; it is the only reason chord emits today.
const notificationReasonUserInputRequired = "user_input_required"

// NotificationPayload is the notification event payload.
type NotificationPayload struct {
	Message string `json:"message"`
	Reason  string `json:"reason,omitempty"`
	AgentID string `json:"agent_id,omitempty"`
}

// DoneCompletionPayload is the done_completion event payload.
type DoneCompletionPayload struct {
	CallID  string `json:"call_id,omitempty"`
	Report  string `json:"report"`
	Reason  string `json:"reason,omitempty"`
	Status  string `json:"status,omitempty"`
	AgentID string `json:"agent_id,omitempty"`
	Mode    string `json:"mode,omitempty"`
}

// AgentStartedPayload is emitted when a delegated SubAgent starts running.
type AgentStartedPayload struct {
	AgentID       string `json:"agent_id"`
	TaskID        string `json:"task_id"`
	AgentType     string `json:"agent_type,omitempty"`
	Description   string `json:"description,omitempty"`
	ParentAgentID string `json:"parent_agent_id,omitempty"`
	ParentTaskID  string `json:"parent_task_id,omitempty"`
}

// AgentNotifyPayload is a non-blocking update from a delegated SubAgent.
type AgentNotifyPayload struct {
	AgentID       string `json:"agent_id"`
	TaskID        string `json:"task_id"`
	AgentType     string `json:"agent_type,omitempty"`
	ParentAgentID string `json:"parent_agent_id,omitempty"`
	ParentTaskID  string `json:"parent_task_id,omitempty"`
	TargetAgentID string `json:"target_agent_id,omitempty"`
	TargetTaskID  string `json:"target_task_id,omitempty"`
	Kind          string `json:"kind,omitempty"`
	Subtype       string `json:"subtype,omitempty"`
	Message       string `json:"message"`
}

// AgentDonePayload is the terminal completion report from a delegated SubAgent.
type AgentDonePayload struct {
	AgentID       string `json:"agent_id"`
	TaskID        string `json:"task_id"`
	AgentType     string `json:"agent_type,omitempty"`
	ParentAgentID string `json:"parent_agent_id,omitempty"`
	ParentTaskID  string `json:"parent_task_id,omitempty"`
	Summary       string `json:"summary"`
	Message       string `json:"message"`
}

// LocalShellPayload is the local_shell_result event payload.
type LocalShellPayload struct {
	Command string `json:"command"`
	Output  string `json:"output"`
	Failed  bool   `json:"failed"`
	Error   string `json:"error,omitempty"`
}

// BackgroundResultPayload is the background_result event payload: the durable
// result of a finished background job, which is also the only delivery channel
// for the JOB RESULT card.
// SessionID and MessageIndex identify the source durable transcript row.
// They do not change the gateway's active session.
type BackgroundResultPayload struct {
	SessionID     string `json:"session_id,omitempty"`
	MessageIndex  int    `json:"message_index"`
	TargetAgentID string `json:"target_agent_id,omitempty"`
	Content       string `json:"content"`
}

// mainAgentID is how chord headless names the main session in the
// target_agent_id field of its payloads (Chord's identity.MainAgentID). Every
// other value names a SubAgent.
const mainAgentID = "main"

// ContextNoticePayload is the context_notice event payload: a durable
// context-pressure warning. Level mirrors the three compaction-gate overlays
// (pressure, imminent, warning). TargetAgentID attributes the notice to the
// agent that emitted it; "main" is the main session.
type ContextNoticePayload struct {
	SessionID     string `json:"session_id,omitempty"`
	MessageIndex  int    `json:"message_index"`
	TargetAgentID string `json:"target_agent_id,omitempty"`
	Level         string `json:"level"`
	Message       string `json:"message"`
}

// HeadlessEnvelope is the JSON envelope from chord headless stdout.
type HeadlessEnvelope struct {
	Type    string          `json:"type"`
	Seq     uint64          `json:"seq,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// WorkdirSnapshot is the checkout the agent is using. Generation changes
// whenever the binding moves, which is what lets a client discard a snapshot
// taken before a mid-session worktree switch.
type WorkdirSnapshot struct {
	Path       string `json:"path"`
	WorktreeID string `json:"worktree_id,omitempty"`
	Generation int    `json:"generation,omitempty"`
}

// StatusResponse is the payload for type="status_response".
type StatusResponse struct {
	MCP          *MCPStatusSnapshot    `json:"mcp,omitempty"`
	WorkflowRuns []WorkflowRunProgress `json:"workflow_runs,omitempty"`

	InputQueue     *InputQueue        `json:"input_queue,omitempty"`
	Workspace      string             `json:"workspace"`
	SessionID      string             `json:"session_id"`
	PausedInputs   *PausedInputs      `json:"paused_inputs,omitempty"`
	Busy           bool               `json:"busy"`
	RunningJobs    int                `json:"running_jobs"`
	Phase          string             `json:"phase"`
	PhaseDetail    string             `json:"phase_detail"`
	CurrentRole    string             `json:"current_role,omitempty"`
	PendingConfirm *ConfirmPayload    `json:"pending_confirm,omitempty"`
	Questions      []*QuestionPayload `json:"questions"`
	PendingHandoff *HandoffPayload    `json:"pending_handoff,omitempty"`
	LastError      string             `json:"last_error"`
	LastOutcome    string             `json:"last_outcome"`
	UpdatedAt      string             `json:"updated_at"`
	// Workdir is the effective checkout; non-empty WorktreeID means the agent
	// moved off the main checkout, which is worth surfacing because /bind and
	// relative paths resolve against it.
	Workdir *WorkdirSnapshot `json:"workdir,omitempty"`
	// QuestionBindingID and QuestionsNextAfterID drive history pagination. A
	// history page holds at most 32 records, so a long session can otherwise
	// leave an older question unreachable through /answer @<id>.
	QuestionBindingID    string `json:"question_binding_id,omitempty"`
	QuestionsNextAfterID string `json:"questions_next_after_id,omitempty"`
}

// ModelsResponse is the models_response envelope payload. Chord answers every
// models command with one of these; Status carries the human-readable pool list
// Chord already formats for TUI display.
type ModelsResponse struct {
	RequestID string `json:"request_id,omitempty"`
	OK        bool   `json:"ok"`
	Message   string `json:"message,omitempty"`
	Status    string `json:"status,omitempty"`
}

// RoleInfo describes one switchable main-agent role in a role list.
type RoleInfo struct {
	Name    string `json:"name"`
	Current bool   `json:"current,omitempty"`
}

// RoleResponse is the payload for type="role_response". Roles is ordered
// (builder first, planner second when configured, then custom roles
// alphabetically) and lists only main-mode roles.
type RoleResponse struct {
	OK      bool       `json:"ok"`
	Message string     `json:"message,omitempty"`
	Role    string     `json:"role,omitempty"`
	Roles   []RoleInfo `json:"roles,omitempty"`
}

// TodoItem represents a todo item from the chord process.
type TodoItem struct {
	ID         string `json:"id"`
	Content    string `json:"content"`
	Status     string `json:"status"`
	ActiveForm string `json:"active_form,omitempty"`
}

// applyPendingConfirm records a freshly-received confirm_request payload and
// clears any prior expired-confirm marker so the new request supersedes it.
func (s *ControlState) applyPendingConfirm(c *ConfirmPayload) {
	s.PendingConfirm = c
	s.ExpiredConfirm = nil
}

// applyQuestionState uses copy-on-write so outbound event snapshots remain
// immutable while later answers update the process state.
func (s *ControlState) applyQuestionState(q *QuestionPayload) bool {
	if q == nil || q.RequestID == "" {
		return false
	}
	if !newerQuestionState(q, s.Questions[q.RequestID]) {
		return false
	}
	next := make(map[string]*QuestionPayload, len(s.Questions)+1)
	maps.Copy(next, s.Questions)
	next[q.RequestID] = q
	s.Questions = next
	s.LastQuestion = q
	if q.Outcome != "" {
		s.LastQuestionResolved = q
	}
	return true
}

func newerQuestionState(q, old *QuestionPayload) bool {
	return old == nil || old.Version < q.Version ||
		(old.Version == q.Version && old.RevisionResult == nil && q.RevisionResult != nil)
}

func (s ControlState) uniquePendingQuestion() *QuestionPayload {
	var result *QuestionPayload
	for _, q := range s.Questions {
		if q.Outcome != "" {
			continue
		}
		if result != nil {
			return nil
		}
		result = q
	}
	return result
}
func (s ControlState) pendingQuestionCount() int {
	n := 0
	for _, q := range s.Questions {
		if q.Outcome == "" {
			n++
		}
	}
	return n
}
func (s ControlState) questionForNotification() *QuestionPayload {
	if s.LastQuestion != nil {
		return s.LastQuestion
	}
	return s.uniquePendingQuestion()
}

func (s *ControlState) applyPendingHandoff(h *HandoffPayload) {
	s.PendingHandoff = h
	s.ExpiredHandoff = nil
}

// applyHandoffCancelled clears the pending handoff when a cancelled event
// targets it: an empty request ID matches any pending handoff, while a
// non-empty one must equal the pending request ID so a late event cannot clear
// a newer pending handoff. It records the cleared request in ExpiredHandoff so
// the router notifies the user and resolves late replies, and reports whether
// a pending handoff was actually cleared.
func (s *ControlState) applyHandoffCancelled(requestID string) bool {
	if s.PendingHandoff == nil {
		return false
	}
	if requestID != "" && requestID != s.PendingHandoff.RequestID {
		return false
	}
	s.ExpiredHandoff = s.PendingHandoff
	s.PendingHandoff = nil
	return true
}

// applyStatusResponse merges a chord-headless status_response envelope into
// the aggregated state, clearing expired-pending markers when the response
// reports any active pending interaction.
func (s *ControlState) applyStatusResponse(resp *StatusResponse) {
	if resp == nil {
		return
	}
	if s.SessionID != resp.SessionID {
		s.MCP = nil
		s.resetWorkflowProgress()
		s.Questions = nil
		s.LastQuestion = nil
		s.LastQuestionResolved = nil
	}
	if resp.CurrentRole != "" && resp.CurrentRole != s.CurrentRole {
		s.MCP = nil
	}
	s.applyMCPStatus(resp.MCP)
	if resp.WorkflowRuns != nil {
		s.WorkflowRuns, s.WorkflowRunOrder, s.WorkflowRunsOmitted = snapshotWorkflowRuns(resp.WorkflowRuns, s.workflowRunEventOrder)
		s.workflowRunEventOrder = slices.DeleteFunc(slices.Clone(s.workflowRunEventOrder), func(id string) bool {
			_, exists := s.WorkflowRuns[id]
			return !exists
		})
		s.WorkflowRunsOmittedUnknown = false
	}
	// An omitted projection cannot clear known pending work in this session.
	// Only an explicit summary or a different session replaces that evidence.
	if s.SessionID != resp.SessionID || resp.PausedInputs != nil {
		s.PausedInputs = resp.PausedInputs
	}
	s.SessionID = resp.SessionID
	s.setAgentBusy(resp.Busy)
	s.RunningJobs = resp.RunningJobs
	s.Phase = resp.Phase
	s.PhaseDetail = resp.PhaseDetail
	if resp.CurrentRole != "" {
		s.CurrentRole = resp.CurrentRole
	}
	s.PendingConfirm = resp.PendingConfirm
	questions := resp.Questions
	// A full snapshot merges the history in one copy instead of cloning it
	// once for each question, which would make restoration quadratic.
	if len(questions) > 0 {
		next := s.Questions
		copied := false
		for _, q := range questions {
			if q == nil || q.RequestID == "" || !newerQuestionState(q, next[q.RequestID]) {
				continue
			}
			if !copied {
				next = maps.Clone(s.Questions)
				if next == nil {
					next = make(map[string]*QuestionPayload, len(questions))
				}
				copied = true
			}
			next[q.RequestID] = q
			s.LastQuestion = q
			if q.Outcome != "" {
				s.LastQuestionResolved = q
			}
		}
		s.Questions = next
	}
	s.PendingHandoff = resp.PendingHandoff
	if resp.PendingConfirm != nil || s.pendingQuestionCount() > 0 || resp.PendingHandoff != nil {
		s.ExpiredConfirm = nil
		s.ExpiredHandoff = nil
	}
	s.LastError = resp.LastError
	s.UpdatedAt = resp.UpdatedAt
	s.LastOutcome = resp.LastOutcome
	// Absent means "unchanged", not "cleared": a status_response that omits the
	// workdir must not drop a known checkout.
	if resp.Workdir != nil {
		s.Workdir = *resp.Workdir
	}
	if resp.QuestionBindingID != "" {
		s.QuestionBindingID = resp.QuestionBindingID
	}
	s.QuestionsNextAfterID = resp.QuestionsNextAfterID
}

// ensureTurnWindow starts a window on the first indication of agent work. Controls
// that continue or cancel active work keep its start time and counters until
// the terminal event, independently of status snapshots changing Busy.
func (s *ControlState) ensureTurnWindow(now time.Time) {
	if s.TurnStartedAt.IsZero() {
		s.TurnStartedAt = now
		s.TurnToolCalls = 0
		s.TurnRetries = 0
	}
}

func (s *ControlState) setAgentBusy(busy bool) {
	s.agentBusy = busy
	s.Busy = busy || s.PendingLocalShells > 0
}

func (s *ControlState) beginLocalShell(now time.Time) {
	if s.PendingLocalShells == 0 {
		s.agentBusy = s.Busy
		s.LocalShellStartedAt = now
	}
	s.PendingLocalShells++
	s.Busy = true
}

func (s *ControlState) finishLocalShell() {
	if s.PendingLocalShells == 0 {
		return
	}
	s.PendingLocalShells--
	if s.PendingLocalShells == 0 {
		s.LocalShellStartedAt = time.Time{}
	}
	s.Busy = s.agentBusy || s.PendingLocalShells > 0
}

// resetTurnWindow drops progress belonging to an abandoned session or process.
func (s *ControlState) resetTurnWindow() {
	s.TurnStartedAt = time.Time{}
	s.TurnToolCalls = 0
	s.TurnRetries = 0
	s.LastTurnDuration = 0
	s.LastTurnToolCalls = 0
	s.LastTurnRetries = 0
}

// finishTurnWindow snapshots the counters for the completion notification and
// clears them. A window that was never opened leaves the summary empty instead
// of re-reporting an earlier turn.
func (s *ControlState) finishTurnWindow(now time.Time) {
	s.LastTurnDuration = 0
	if !s.TurnStartedAt.IsZero() {
		if elapsed := now.Sub(s.TurnStartedAt); elapsed > 0 {
			s.LastTurnDuration = elapsed
		}
	}
	s.LastTurnToolCalls = s.TurnToolCalls
	s.LastTurnRetries = s.TurnRetries
	s.TurnStartedAt = time.Time{}
	s.TurnToolCalls = 0
	s.TurnRetries = 0
}

type QuestionRevision struct {
	QuestionID string   `json:"question_id"`
	ResultID   string   `json:"result_id"`
	Selected   []string `json:"selected"`
	Outcome    string   `json:"outcome"`
}
