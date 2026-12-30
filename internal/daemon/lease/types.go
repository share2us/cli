// SPDX-License-Identifier: GPL-3.0-only

// Package lease is the slice 2 guard-lease state machine (docs/design/guard-lease.md, "Slice 2 state table
// (2026-12-30)" and the owner decisions of 2026-12-30).
//
// One lease per delivered request; a window may hold several. The machine is pure and deterministic: every event
// is a method call that returns the Effects the caller must carry out (send a status, paste a task, type a
// reminder, press Esc, switch the window guard). Time comes from an injected clock. The only I/O is the
// persistence helpers in persist.go. Nothing here is wired into delivery yet (slice 2a).
package lease

import "time"

// State is a lease's place in the state table.
type State string

const (
	// Pending: accepted, not typed yet (the window's paste lock is held or a dialog shows).
	Pending State = "pending"
	// Typed: the paste was sent and Enter pressed; which turn runs it is not known.
	Typed State = "typed"
	// Owned: typed into an idle window and the first UserPromptSubmit after the paste carried a new prompt id.
	Owned State = "owned"
	// Interrupted: an Interrupt ended a turn while the lease was unreported.
	Interrupted State = "interrupted"
	// Reported: report(request_id) arrived; the text is held until the lease ends.
	Reported State = "reported"
	// Reminded: the window went idle with no report; one reminder was typed (row 17, owner 2026-12-30).
	Reminded State = "reminded"
	// Lingering: the request is already final (cancelled or failed at the deadline) but unreported, so its text
	// may still run.
	Lingering State = "lingering"
	// Ended: closed; nothing more is sent for it except at most one late follow-up.
	Ended State = "ended"
)

// EnterState says whether Enter was pressed on a lease's typed task, as far as the caller knows. Persisted, so a
// restart still tells "not submitted" from "submitted" and from "unknown".
type EnterState string

const (
	EnterUnknown EnterState = ""    // never recorded (a paste a crash or a timeout cut off): say nothing either way
	EnterNo      EnterState = "no"  // the text was not submitted (cancelled before Enter, or never shown)
	EnterYes     EnterState = "yes" // Enter was pressed on the confirmed text
)

// Agent is the kind of session the lease was delivered into.
type Agent string

const (
	Claude Agent = "claude"
	// Codex runs no hook on Esc, so Interrupt never applies to a Codex lease (design, "Codex notes").
	Codex Agent = "codex"
)

// Status is what the sender is told.
type Status string

const (
	StatusWaiting   Status = "waiting" // informational, not final
	StatusDone      Status = "done"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
)

// Final says why a request went final before its lease ended.
type Final string

const (
	FinalNone      Final = ""
	FinalCancelled Final = "cancelled"
	FinalDeadline  Final = "deadline"
)

// Lease is one delivered request. The exported fields are what Save persists.
type Lease struct {
	Request       string `json:"request"`
	Session       string `json:"session"`
	Window        string `json:"window"`
	Agent         Agent  `json:"agent"`
	PID           int    `json:"pid"`
	ProcStart     int64  `json:"proc_start"` // process start time (fact 4: pid + start time detects reuse)
	State         State  `json:"state"`
	OwnedPromptID string `json:"owned_prompt_id,omitempty"`
	HasReport     bool   `json:"has_report,omitempty"`
	Report        string `json:"report,omitempty"` // already-scanned sender text (see Manager.Report)
	Unverified    bool   `json:"unverified,omitempty"`
	FinalSent     bool   `json:"final_sent,omitempty"`
	FinalStatus   Status `json:"final_status,omitempty"` // the final status sent (picks the late follow-up reason)
	FinalReason   string `json:"final_reason,omitempty"`
	Reminded      bool   `json:"reminded,omitempty"`
	Final         Final  `json:"final,omitempty"` // cancel/deadline kind
	LateSent      bool   `json:"late_sent,omitempty"`
	ReleaseAsked  bool   `json:"release_asked,omitempty"`
	EscSent       bool   `json:"esc_sent,omitempty"`
	// ReportTurnDone is sticky: the turn that carried the report has ended (a turn end seen after the report, or
	// the report came after its own Stop). A later turn never clears it; it decides the ended-early note and lets
	// the next quiet end the lease.
	ReportTurnDone bool `json:"report_turn_done,omitempty"`
	// OwnStopped: owned, unreported, and its own Stop arrived (row 13); it ends done with LastMessage at the next
	// quiet or idle, or at once if it is ended some other way first. Persisted with LastMessage so a restart in the
	// quiet period does not send a finished task down the reminder path.
	OwnStopped  bool   `json:"own_stopped,omitempty"`
	LastMessage string `json:"last_message,omitempty"` // Stop's last_assistant_message, already scanned by the caller, capped
	// Strict: the task runs under the read-only (--agent-strict) guard. Persisted so a restart never weakens it.
	Strict bool `json:"strict,omitempty"`
	// Detached: pending, and the caller has no text to type for it (restored after a restart that lost it). Never
	// pasted until Attach; its deadline ends it as not started.
	Detached bool `json:"detached,omitempty"`
	// RemindFrom: the state a reminded lease came from, so a reminder that could not be typed (ReminderFailed)
	// puts it back.
	RemindFrom    State  `json:"remind_from,omitempty"`
	PasteSent     bool   `json:"paste_sent,omitempty"`      // the task text was handed to Paste (never twice)
	PasteInFlight bool   `json:"paste_in_flight,omitempty"` // Paste emitted, PasteResult not yet seen
	PasteGen      uint64 `json:"-"`                         // counts the Paste effects emitted (runtime only)
	// Entered: whether Enter was pressed on the task (MarkEntered). Project: the project the window's session was
	// bound to when the task was delivered (a late follow-up from a resumed process must come from the same one).
	Entered EnterState `json:"entered,omitempty"`
	// Begun: a turn that carried the typed (not owned) task started, under BegunPromptID ("" when the hook had no id):
	// its task runs (ReasonTurnStarted was sent once). Persisted, so a restart still knows it ran.
	Begun         bool   `json:"begun,omitempty"`
	BegunPromptID string `json:"begun_prompt_id,omitempty"`
	Project       string `json:"project,omitempty"`
	// Deadline: when the request's hold ends (from its CreatedAt), persisted so a restart keeps it.
	Deadline time.Time `json:"deadline,omitempty"`
	Opened   time.Time `json:"opened"`
	EndedAt  time.Time `json:"ended_at,omitempty"`
	Seq      uint64    `json:"seq"`

	// Runtime only (not persisted; a restore starts these from zero).
	pastedAt      time.Time // when the Paste was emitted, then when the caller started it (PasteStarted)
	started       bool      // the caller started the in-flight paste: PasteTimeout runs from pastedAt only then
	eligible      bool      // pasted into an idle window with no other open lease: may become owned
	candidate     string    // new prompt id seen before PasteResult confirmed the paste
	candStopped   bool      // the candidate's Stop also came before PasteResult (applied when it becomes owned)
	candCut       bool      // an Interrupt cut the candidate's turn before PasteResult: the confirmed paste is interrupted
	candLastMsg   string    // runtime only on purpose: a restored in-flight paste becomes typed + unverified, never owned
	turnEnded     bool      // reported, and a turn end was seen since with no new turn after it
	force         bool      // Force send: skip the dialog wait
	notBefore     time.Time // a paste the caller could not start (PasteSkipped) is not pumped again before this
	begunEarly    bool      // a turn carrying its task started while its paste was still in flight (told at PasteResult)
	begunEarlyID  string    // that turn's prompt id
	endAfterEnter bool      // a turn ended in the window after its Enter (the turn running then is over)
}

// open reports whether the lease still holds its window's guard.
func (l *Lease) open() bool { return l.State != Ended }

// Effect is an action the caller performs. The machine never does I/O for these itself.
type Effect interface{ isEffect() }

// SendStatus tells the sender something. Text is a report exactly as the caller passed it to Report, which is
// already secret-scanned sender text (the replyForSender equivalent: scan cap+margin, then cut), or, with NoReport,
// the turn's last message as the caller passed it to Stop, scanned the same way before it reached the machine
// (the lease file never sees raw text either way). When Note is set the
// caller leads the text with the ended-early note (WithEndedEarlyNote). LateFollowUp marks a report that arrived
// after the request already went final with a cancelled or failed status.
type SendStatus struct {
	Request      string
	Status       Status
	Text         string
	Reason       string
	Note         bool
	NoReport     bool // Text is the turn's last message, not a report (row 13)
	LateFollowUp bool

	// The lease as it was when the status was created (stamp): its caller may run after the lease is pruned.
	Session, Window     string
	PasteSent, Reminded bool
	Entered             EnterState
	// Begun: a turn carrying the task was seen to start (Lease.Begun). Owned: the lease proved a turn its own.
	Begun, Owned bool
}

// Paste types the delivered task into the window (Enter included). Emitted at most once per request, except after
// a PasteSkipped (nothing was typed). Gen is the lease's PasteGen when it was emitted: the caller runs it only while
// the lease still has that paste in flight.
type Paste struct {
	Request, Window string
	Gen             uint64
}

// TypeText types a reminder into the window (row 17). At most once per request.
type TypeText struct{ Request, Window, Text string }

// PressEsc presses Escape once in the window (row 36).
type PressEsc struct{ Request, Window string }

// GuardChanged switches the window guard.
type GuardChanged struct {
	Window string
	On     bool
}

// CheckLiveness asks the caller to check the window's process (pid + start time) and call ProcessGone if it is
// gone (row 23).
type CheckLiveness struct {
	Window    string
	PID       int
	ProcStart int64
}

// AskRelease sends the owner the release ask for a lease stuck past the stale period (row 41, slice 4).
type AskRelease struct{ Request, Window string }

func (SendStatus) isEffect()    {}
func (Paste) isEffect()         {}
func (TypeText) isEffect()      {}
func (PressEsc) isEffect()      {}
func (GuardChanged) isEffect()  {}
func (CheckLiveness) isEffect() {}
func (AskRelease) isEffect()    {}

// EndedEarlyNote is the exact wording of internal/daemon typedEndedEarlyNote (a test in package daemon pins it).
const EndedEarlyNote = "The turn in that window ended before Share2Us saw it finish."

// WithEndedEarlyNote leads an already-scanned report with the ended-early note, exactly as
// internal/daemon typedReportForSender does: the note goes first so a later length cap can never drop it.
func WithEndedEarlyNote(scanned string) string {
	return "(Share2Us: " + EndedEarlyNote + " This is the answer the agent reported before that.)\n\n" + scanned
}

// ReminderText is typed into the window once for an unreported lease at idle (row 17).
func ReminderText(request string) string {
	return "Share2Us: request " + request + " has no report yet. Call report with request_id " + request + " and its result."
}
