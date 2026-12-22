// Provides audit logging functionality.

package internal

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// Compile-time checks that handlers implement io.Closer.
var (
	_ io.Closer = (*JSONHandler)(nil)
	_ io.Closer = (*LogHandler)(nil)
	_ io.Closer = (*ChannelHandler)(nil)
	_ io.Closer = (*NopHandler)(nil)
	_ io.Closer = (*CloseableChannelHandler)(nil)
	_ io.Closer = (*Auditor)(nil)
)

// Action represents the type of action being audited.
type Action string

// Audit action constants.
const (
	ActionLoad       Action = "load"
	ActionParse      Action = "parse"
	ActionGet        Action = "get"
	ActionSet        Action = "set"
	ActionDelete     Action = "delete"
	ActionValidate   Action = "validate"
	ActionExpand     Action = "expand"
	ActionSecurity   Action = "security"
	ActionError      Action = "error"
	ActionFileAccess Action = "file_access"
)

// Event represents a single audit log entry.
type Event struct {
	Timestamp time.Time `json:"timestamp"`
	Action    Action    `json:"action"`
	Key       string    `json:"key,omitempty"`
	File      string    `json:"file,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Success   bool      `json:"success"`
	Masked    bool      `json:"masked,omitempty"`
	// Details is reserved free-form context. No Auditor method populates it
	// today; the field is kept because Event is publicly aliased as
	// env.AuditEvent and removing it would break that API.
	Details  string `json:"details,omitempty"`
	Duration int64  `json:"duration_ns,omitempty"`
}

// Handler defines the interface for audit log handlers.
type Handler interface {
	Log(event Event) error
	Close() error
}

// JSONHandler writes audit events as JSON to an io.Writer.
type JSONHandler struct {
	mu     sync.Mutex
	writer io.Writer
}

// NewJSONHandler creates a new JSONHandler.
//
// OWNERSHIP: the handler takes ownership of w — Close (including the one
// reached through Loader.Close → Auditor.Close) closes w, so never pass
// os.Stdout/os.Stderr or another shared stream (see docs/SECURITY.md).
func NewJSONHandler(w io.Writer) *JSONHandler {
	// A nil writer would nil-panic on the first Log: through an Auditor that
	// panic is contained (safeHandlerLog) but every audit event is lost (and
	// under AuditFailClosed every operation fails); used directly it crashes
	// the caller. Fall back to stderr, matching NewLogHandler(nil).
	if w == nil {
		w = os.Stderr
	}
	return &JSONHandler{writer: w}
}

// Log writes an audit event as JSON.
func (h *JSONHandler) Log(event Event) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("failed to marshal audit event: %w", err)
	}
	if _, err := h.writer.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("failed to write audit event: %w", err)
	}
	return nil
}

// Close implements Handler. It closes the writer given to NewJSONHandler
// (the handler owns it) — pass a dedicated file handle, never a shared
// stream like os.Stdout.
//
// The mutex is held across the close so Close serializes against a concurrent
// Log. The Auditor's RWMutex already serializes handler.Log against
// handler.Close, so the lock is redundant when the handler is used through an
// Auditor — but a JSONHandler used directly (outside an Auditor) by multiple
// goroutines previously raced here: Close closed the writer without taking
// h.mu. Holding the lock makes the handler independently Close-safe.
func (h *JSONHandler) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if closer, ok := h.writer.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// LogHandler writes audit events using the standard log package.
type LogHandler struct {
	mu     sync.Mutex
	logger *log.Logger
}

// NewLogHandler creates a new LogHandler.
func NewLogHandler(logger *log.Logger) *LogHandler {
	if logger == nil {
		logger = log.New(os.Stderr, "[AUDIT] ", log.LstdFlags)
	}
	return &LogHandler{logger: logger}
}

// Log writes an audit event using the logger.
//
// SECURITY (SEC-007): action and key are rendered %q (quoted, escapes
// escaped) like reason and file. Events reach handlers directly through the
// public Event type too — bypassing the Auditor's key sanitization — and an
// unquoted key containing a newline would forge the audit records after it
// (CWE-117). The quoting changes the on-disk line format: consumers parsing
// this stream must read quoted fields.
func (h *LogHandler) Log(event Event) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	var msg string
	if event.Key != "" {
		msg = fmt.Sprintf("action=%q key=%q success=%v reason=%q",
			event.Action, event.Key, event.Success, event.Reason)
	} else {
		msg = fmt.Sprintf("action=%q success=%v reason=%q",
			event.Action, event.Success, event.Reason)
	}
	if event.File != "" {
		msg += fmt.Sprintf(" file=%q", event.File)
	}
	if event.Duration > 0 {
		if event.Duration < 1e6 {
			msg += fmt.Sprintf(" duration=%dμs", event.Duration/1e3)
		} else {
			msg += fmt.Sprintf(" duration=%.2fms", float64(event.Duration)/1e6)
		}
	}
	h.logger.Println(msg)
	return nil
}

// Close implements Handler.
func (h *LogHandler) Close() error {
	return nil
}

// ChannelHandler sends audit events to a channel.
//
// Channel Ownership: This handler does NOT own the channel. The caller is
// responsible for closing the channel when done. The handler's Close() method
// does nothing because closing a send-only channel (chan<-) would panic if
// the caller hasn't finished receiving.
//
// Blocking Behavior: This handler blocks if the channel buffer is full.
// Use a buffered channel if non-blocking behavior is required. A blocked
// send is not just this event's problem: the Auditor holds its lock across
// handler.Log, so one stuck send freezes every other Log* call AND
// Auditor.Close() — and Close runs from Loader cleanup, hanging process
// shutdown. Drain the channel for as long as the auditor is open.
//
// Example:
//
//	ch := make(chan Event, 100)
//	handler := NewChannelHandler(ch)
//	// Start consumer goroutine
//	go func() {
//	    for event := range ch {
//	        process(event)
//	    }
//	}()
//	// ... use handler ...
//	handler.Close() // Does NOT close ch
//	close(ch)       // Caller must close the channel to signal EOF to receiver
type ChannelHandler struct {
	ch chan<- Event
}

// NewChannelHandler creates a new ChannelHandler that sends events to the
// provided channel. The caller retains ownership of the channel and must
// close it when finished to signal EOF to receivers.
//
// ch must not be nil; Log on a handler constructed with a nil channel
// returns an error for every event (a send on a nil channel would otherwise
// block forever).
func NewChannelHandler(ch chan<- Event) *ChannelHandler {
	return &ChannelHandler{ch: ch}
}

// Log sends an audit event to the channel.
// This method blocks if the channel is full.
// A nil channel returns an error instead of blocking forever (a send on a
// nil channel never completes).
func (h *ChannelHandler) Log(event Event) error {
	if h.ch == nil {
		return fmt.Errorf("audit channel is nil; event dropped")
	}
	h.ch <- event
	return nil
}

// Close implements Handler.
// NOTE: This method does NOT close the underlying channel because the handler
// does not own it. The caller must close the channel separately.
func (h *ChannelHandler) Close() error {
	return nil
}

// CloseableChannelHandler sends audit events to a channel and owns the channel
// lifecycle. Unlike ChannelHandler, this handler creates its own channel and
// closes it when Close() is called.
//
// DEADLOCK SCOPE: the done-channel unblocking only works when this handler is
// used DIRECTLY. Behind an Auditor, logEvent holds the auditor's read lock
// across handler.Log while Close needs the write lock — a Log blocked on a
// full channel with no consumer wedges Auditor.Close before close(done) can
// run, exactly like ChannelHandler's documented blocking behavior. Always
// drain the channel for as long as the handler can receive events (the
// bufferSize > 0 constructor argument only delays, never removes, that
// requirement).
//
// This is useful when you want the handler to manage the complete lifecycle
// of the channel, ensuring receivers are properly signaled when the handler
// is closed.
//
// Example:
//
//	handler := NewCloseableChannelHandler(100)
//	// Get the channel for receiving
//	ch := handler.Channel()
//	// Start consumer goroutine
//	go func() {
//	    for event := range ch {
//	        process(event)
//	    }
//	    fmt.Println("Channel closed, consumer exiting")
//	}()
//	// ... use handler ...
//	handler.Close() // Closes the channel, consumer goroutine exits gracefully
type CloseableChannelHandler struct {
	ch        chan Event
	done      chan struct{} // closed in Close() to unblock Log() without panic
	closeMu   sync.Mutex
	closeOnce sync.Once // ensures done/ch are closed exactly once
	dropped   atomic.Int64
}

// NewCloseableChannelHandler creates a new CloseableChannelHandler with a
// buffered channel of the specified size. The handler owns the channel and
// will close it when Close() is called.
func NewCloseableChannelHandler(bufferSize int) *CloseableChannelHandler {
	if bufferSize < 0 {
		bufferSize = 0
	}
	return &CloseableChannelHandler{
		ch:   make(chan Event, bufferSize),
		done: make(chan struct{}),
	}
}

// Channel returns the underlying channel for receiving events.
// The returned channel will be closed when Close() is called.
func (h *CloseableChannelHandler) Channel() <-chan Event {
	return h.ch
}

// Log sends an audit event to the channel.
//
// For buffered channels, the send is non-blocking: if the buffer is full the
// event is dropped and an error is returned. For unbuffered channels (buffer
// size 0), the send blocks until a receiver is ready or the handler is closed.
//
// closeMu is held during the send to prevent Close() from closing the channel
// concurrently, which would cause a send-on-closed-channel panic. For
// unbuffered channels, Close() closes the done channel before acquiring
// closeMu so that a blocked send can be interrupted without a deadlock.
func (h *CloseableChannelHandler) Log(event Event) error {
	h.closeMu.Lock()
	defer h.closeMu.Unlock()

	select {
	case <-h.done:
		h.dropped.Add(1)
		return fmt.Errorf("handler is closed")
	default:
	}

	if cap(h.ch) == 0 {
		// Unbuffered: block until the event is received or the handler closes.
		select {
		case h.ch <- event:
			return nil
		case <-h.done:
			h.dropped.Add(1)
			return fmt.Errorf("handler is closed")
		}
	}

	// Buffered: non-blocking send, drop the event if the buffer is full.
	select {
	case h.ch <- event:
		return nil
	default:
		h.dropped.Add(1)
		return fmt.Errorf("audit channel full, event dropped")
	}
}

// DroppedEvents returns how many events this handler discarded — a full
// buffer with no consumer, or sends attempted after Close (GEN-001: drops
// were previously observable only through the returned error, which
// best-effort callers discard). The counter never resets.
func (h *CloseableChannelHandler) DroppedEvents() int64 {
	return h.dropped.Load()
}

// Close implements Handler.
//
// Closes done first (via closeOnce, without holding closeMu) so that any Log()
// call blocked on an unbuffered send is interrupted immediately. Only then does
// it acquire closeMu to close the event channel, guaranteeing no send is in
// progress when the channel is closed. Safe to call multiple times.
func (h *CloseableChannelHandler) Close() error {
	h.closeOnce.Do(func() {
		// Signal shutdown. This unblocks any Log() waiting on an unbuffered
		// send before we contend on closeMu.
		close(h.done)

		// Wait for any in-flight Log() to finish its send, then close ch.
		h.closeMu.Lock()
		close(h.ch)
		h.closeMu.Unlock()
	})
	return nil
}

// IsClosed returns true if the handler has been closed.
func (h *CloseableChannelHandler) IsClosed() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

// NopHandler discards all audit events.
type NopHandler struct{}

// NewNopHandler creates a new NopHandler.
func NewNopHandler() *NopHandler {
	return &NopHandler{}
}

// Log does nothing.
func (h *NopHandler) Log(event Event) error {
	return nil
}

// Close does nothing.
func (h *NopHandler) Close() error {
	return nil
}

// IsSensitiveFunc is a function type that determines if a key is sensitive.
type IsSensitiveFunc func(key string) bool

// MaskerFunc is a function type that masks a key-value pair.
type MaskerFunc func(key, value string) string

// Auditor provides audit logging functionality.
type Auditor struct {
	handler     Handler
	masker      MaskerFunc
	isSensitive IsSensitiveFunc
	enabled     atomic.Bool
	mu          sync.RWMutex
	// closed names the Close() state so SetEnabled(true) cannot resurrect a
	// closed auditor (its handler's resources may already be released).
	// closeErr latches the first handler.Close result so repeated Close
	// calls are idempotent (mu-guarded, like closed).
	closed   bool
	closeErr error
	// failClosed arms GEN-001 fail-closed semantics: handler failures then
	// latch the first error for TakeFailure instead of being silently
	// discarded by the caller.
	failClosed atomic.Bool
	failureMu  sync.Mutex
	failureErr error
	// failures counts audit events that never reached their handler
	// (handler error, panic, full channel, or a drop in a concurrent
	// disable/close race window) regardless of fail-closed mode, so
	// operators can detect a broken audit pipeline.
	failures atomic.Int64
}

// auditEventPool provides a pool of reusable Event structs.
// This reduces allocations for high-frequency audit logging.
var auditEventPool = sync.Pool{
	New: func() any {
		return &Event{}
	},
}

// getAuditEvent retrieves an Event from the pool.
func getAuditEvent() *Event {
	ev, ok := auditEventPool.Get().(*Event)
	if !ok {
		return &Event{}
	}
	return ev
}

// putAuditEvent returns an Event to the pool after resetting it.
func putAuditEvent(ev *Event) {
	if ev == nil {
		return
	}
	// Clear the event to allow GC to collect referenced strings
	*ev = Event{}
	auditEventPool.Put(ev)
}

// NewAuditor creates a new Auditor with the specified handler.
func NewAuditor(handler Handler, isSensitive IsSensitiveFunc, masker MaskerFunc, enabled bool) *Auditor {
	if handler == nil {
		handler = NewNopHandler()
	}
	if isSensitive == nil {
		isSensitive = func(key string) bool { return false }
	}
	if masker == nil {
		masker = func(key, value string) string { return value }
	}
	a := &Auditor{
		handler:     handler,
		masker:      masker,
		isSensitive: isSensitive,
	}
	a.enabled.Store(enabled)
	return a
}

// logEvent finalizes a pooled event (timestamp, key masking, sensitive flag)
// and hands it to the handler. The caller must hold a.mu.RLock and have
// re-checked a.enabled under that lock.
//
// NOTE: the RLock is held across handler.Log intentionally — it is
// load-bearing. It serializes logEvent against Close()/SetEnabled() (which
// take the write lock). Several handlers (e.g. JSONHandler) are NOT
// internally Close-safe: their Close() closes the writer without taking their
// own lock, so without this serialization a concurrent Auditor.Close() could
// close the writer mid-Write (a data race). Do not move handler.Log outside
// the lock without first making every Handler Close-safe.
func (a *Auditor) logEvent(event *Event, key string) error {
	event.Timestamp = time.Now()
	// Compute the sensitive flag from the ORIGINAL key ONCE, and hand the
	// ORIGINAL to the masker. Order matters twice over: control bytes are
	// identifier boundaries for the anchored patterns, so classifying (or
	// masking with) the sanitized form would miss keys like "DB\nPASS" —
	// sanitized to "DBPASS", the boundary is gone and a re-classifying
	// masker (the default MaskValue re-runs IsKey on its key argument)
	// returns the key in clear.
	sensitive := key != "" && a.safeIsSensitive(key)
	masked := a.maskKey(key, sensitive)
	// SECURITY (SEC-007, key side): sanitize the RENDERED key before it
	// reaches the event. Keys taken from the validated store never contain
	// control characters; keys logged on REJECTION (pattern mismatch,
	// forbidden-key policy) can carry attacker-chosen bytes — a newline in
	// the text rendering would forge subsequent audit records (CWE-117).
	// Over-length keys are capped here so a multi-megabyte invalid key
	// cannot flood the audit log. Valid UTF-8 passes through byte-identical:
	// bytes < 0x20 and 0x7F are never UTF-8 continuation bytes, so no
	// interior multibyte sequence can be damaged. Sanitizing last also
	// bounds the output of a custom masker. This is the single sanitize
	// point; every downstream consumer (handlers, tests) receives it.
	event.Masked = sensitive
	event.Key = SanitizeKeyForLog(masked)
	err := safeHandlerLog(a.handler, *event)
	putAuditEvent(event)
	if err != nil {
		a.recordAuditFailure(err)
	}
	return err
}

// recordAuditFailure accounts an event that never reached the handler and
// arms the fail-closed latch (GEN-001). Shared by the handler-error path
// (logEvent) and the race-window drop path (acquireLogEvent) so the two
// accounting semantics cannot drift.
func (a *Auditor) recordAuditFailure(err error) {
	a.failures.Add(1)
	if a.failClosed.Load() {
		a.failureMu.Lock()
		if a.failureErr == nil {
			a.failureErr = err
		}
		a.failureMu.Unlock()
	}
}

// safeHandlerLog invokes handler.Log with panic protection.
//
// The handler is user-supplied; if it panics, the panic is recovered and
// returned as an error instead of crashing the process. Every call site —
// including the foreground paths (Load/Parse, which call the auditor
// mid-operation) — routes handler.Log through here.
func safeHandlerLog(h Handler, event Event) (err error) {
	defer func() {
		if r := recover(); r != nil {
			// The panic value is user-chosen (possibly secret-bearing) — mask
			// before it reaches the returned error, same contract as the root
			// package's panicError.
			err = fmt.Errorf("audit handler panicked: %v\n%s", MaskInString(fmt.Sprint(r)), debug.Stack())
		}
	}()
	return h.Log(event)
}

// safeHandlerClose invokes handler.Close with panic protection.
// See safeHandlerLog for rationale.
func safeHandlerClose(h Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("audit handler panicked during Close: %v\n%s", MaskInString(fmt.Sprint(r)), debug.Stack())
		}
	}()
	return h.Close()
}

// acquireLogEvent validates the enabled state and returns a pooled event the
// caller can populate, or nil when auditing is disabled.
// On success the caller holds a.mu.RLock and MUST call releaseLogEvent.
func (a *Auditor) acquireLogEvent() (*Event, bool) {
	// Fast path: atomic read avoids lock acquisition when auditing is disabled.
	if !a.enabled.Load() {
		return nil, false
	}
	a.mu.RLock()
	// Re-check under lock: ensures we don't log after a concurrent
	// SetEnabled(false) or Close().
	if !a.enabled.Load() {
		a.mu.RUnlock()
		// GEN-001: the caller passed the fast path, so the event was emitted
		// while auditing was still enabled — this drop happened in the race
		// window of a concurrent disable/close, which is not a clean disable.
		// Account it like every other event that never reached the handler
		// and arm the fail-closed latch (logEvent parity): a compliance
		// caller must not lose the event silently with a nil error.
		a.recordAuditFailure(fmt.Errorf(
			"audit event dropped in a disable/close race window (event emitted while auditing was enabled)"))
		return nil, false
	}
	return getAuditEvent(), true
}

// releaseLogEvent releases the read lock acquired by acquireLogEvent.
func (a *Auditor) releaseLogEvent() {
	a.mu.RUnlock()
}

// Log records an audit event.
func (a *Auditor) Log(action Action, key, reason string, success bool) error {
	event, ok := a.acquireLogEvent()
	if !ok {
		return nil
	}
	defer a.releaseLogEvent()
	event.Action = action
	event.Reason = reason
	event.Success = success
	return a.logEvent(event, key)
}

// LogWithFile records an audit event with file information.
func (a *Auditor) LogWithFile(action Action, key, file, reason string, success bool) error {
	event, ok := a.acquireLogEvent()
	if !ok {
		return nil
	}
	defer a.releaseLogEvent()
	event.Action = action
	event.File = file
	event.Reason = reason
	event.Success = success
	return a.logEvent(event, key)
}

// LogWithDuration records an audit event with timing information.
func (a *Auditor) LogWithDuration(action Action, key, reason string, success bool, duration time.Duration) error {
	event, ok := a.acquireLogEvent()
	if !ok {
		return nil
	}
	defer a.releaseLogEvent()
	event.Action = action
	event.Reason = reason
	event.Success = success
	event.Duration = duration.Nanoseconds()
	return a.logEvent(event, key)
}

// LogError records an error event.
func (a *Auditor) LogError(action Action, key, errMsg string) error {
	return a.Log(action, key, errMsg, false)
}

// SetEnabled enables or disables audit logging. Re-enabling a CLOSED
// auditor is a no-op: the underlying handler's resources (e.g. an open
// file) may already be released, and resuming writes to them was a
// use-after-close hazard (GEN-001).
func (a *Auditor) SetEnabled(enabled bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed && enabled {
		return
	}
	a.enabled.Store(enabled)
}

// IsEnabled returns whether audit logging is enabled.
func (a *Auditor) IsEnabled() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.enabled.Load()
}

// Close closes the underlying handler and disables further logging.
// Subsequent Log* calls become no-ops instead of writing to a handler
// whose resources (e.g. an underlying file) may already be released, and
// SetEnabled(true) can no longer re-enable the closed auditor.
//
// Close takes the same mutex logEvent holds across handler.Log, so a
// handler stuck inside Log — a ChannelHandler blocked on a full channel
// with no consumer — also freezes Close(): Loader cleanup then blocks and
// process shutdown hangs. Keep channel consumers draining (or bound sends)
// for as long as the auditor is open.
func (a *Auditor) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		// Idempotent: a second Close must not re-run handler.Close. For a
		// JSONHandler over *os.File that previously surfaced a spurious
		// "file already closed" error (unlike the once-guarded
		// CloseableChannelHandler, whose second Close returned nil).
		return a.closeErr
	}
	a.enabled.Store(false)
	a.closed = true
	a.closeErr = safeHandlerClose(a.handler)
	return a.closeErr
}

// SetFailClosed arms or disarms fail-closed auditing. When armed, the
// first failed Log* call (handler error, handler panic, or dropped
// channel event) latches its error; TakeFailure then reports it so
// compliance-critical callers can fail the operation whose audit trail
// was lost. Disarming does not clear an already-latched failure.
func (a *Auditor) SetFailClosed(on bool) {
	a.failClosed.Store(on)
}

// TakeFailure returns and clears the latched audit failure. It returns nil
// when no failure was latched (or fail-closed mode was never armed). The
// root Loader calls this at the end of its top-level operations when
// Config.AuditFailClosed is set.
func (a *Auditor) TakeFailure() error {
	a.failureMu.Lock()
	defer a.failureMu.Unlock()
	err := a.failureErr
	a.failureErr = nil
	return err
}

// Failures returns how many audit events never reached their handler
// (handler error, panic, full channel, or a drop in a concurrent
// disable/close race window) since the auditor was created, regardless of
// fail-closed mode. A non-zero value on a healthy system indicates a broken
// or overloaded audit pipeline.
func (a *Auditor) Failures() int64 {
	return a.failures.Load()
}

// maskKey masks a key for audit logging. sensitive must come from
// safeIsSensitive(key) — logEvent already computed it for the Masked flag,
// and running the pattern scan (or a user callback with side effects) twice
// per event doubles the audit path's cost for nothing.
func (a *Auditor) maskKey(key string, sensitive bool) string {
	if key == "" {
		return ""
	}
	if sensitive {
		return a.safeMaskSensitive(key, key)
	}
	return key
}

// maxAuditKeyLength caps the key text carried by one audit event. It equals
// HardMaxKeyLength, so every valid store key fits untruncated; anything
// longer was rejected before it could become one.
const maxAuditKeyLength = 1024

// SanitizeKeyForLog strips control characters (C0 controls and DEL,
// including newline, tab and carriage return) from a key destined for logs,
// audit events or error fields, and caps its length at maxAuditKeyLength.
// The fast path returns the input unchanged — the shape every validated
// store key has — so the per-event cost is one linear scan. The truncation
// may cut the final multibyte rune mid-sequence; the cap bounds log flood,
// and a mangled trailing rune on an over-length rejected key is acceptable.
// Byte policy lives in stripControlChars (shared with removeControlChars)
// so the sanitizers cannot drift again.
func SanitizeKeyForLog(key string) string {
	cleaned, _ := stripControlChars(key, 0, maxAuditKeyLength)
	return cleaned
}

// safeIsSensitive applies the isSensitive callback with panic protection,
// mirroring safeHandlerLog/safeHandlerClose: the callback is user-supplied
// (wired from Config) and a panicking one fails SAFE — the key is treated
// as sensitive and gets masked.
func (a *Auditor) safeIsSensitive(key string) (sensitive bool) {
	defer func() {
		if r := recover(); r != nil {
			sensitive = true
		}
	}()
	return a.isSensitive(key)
}

// safeMaskSensitive applies the masker callback with panic protection; a
// panicking custom masker falls back to hiding the value entirely rather
// than leaking it.
func (a *Auditor) safeMaskSensitive(key, value string) (masked string) {
	defer func() {
		if r := recover(); r != nil {
			masked = "[MASKED]"
		}
	}()
	return a.masker(key, value)
}

// DefaultHandler returns the default audit handler (writes to stderr).
func DefaultHandler() Handler {
	return NewLogHandler(nil)
}
