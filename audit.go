package env

import (
	"io"
	"log"

	"github.com/cybergodev/env/internal"
)

// ============================================================================
// Audit Types (re-exported from internal/audit for backward compatibility)
// ============================================================================

// AuditAction represents the type of action being audited.
// Use these constants with AuditLogger.Log() to record security-relevant events.
type AuditAction = internal.Action

// Audit action constants categorize events for audit logging.
// Use with AuditLogger methods to record security-relevant operations.
const (
	// ActionLoad represents file loading operations.
	ActionLoad AuditAction = internal.ActionLoad
	// ActionParse represents parsing operations for env, JSON, YAML files.
	ActionParse AuditAction = internal.ActionParse
	// ActionGet represents variable retrieval operations.
	ActionGet AuditAction = internal.ActionGet
	// ActionSet represents variable assignment operations.
	ActionSet AuditAction = internal.ActionSet
	// ActionDelete represents variable deletion operations.
	ActionDelete AuditAction = internal.ActionDelete
	// ActionValidate represents validation operations.
	ActionValidate AuditAction = internal.ActionValidate
	// ActionExpand represents variable expansion operations.
	ActionExpand AuditAction = internal.ActionExpand
	// ActionSecurity represents security-related events (path validation, forbidden keys).
	ActionSecurity AuditAction = internal.ActionSecurity
	// ActionError represents error conditions.
	ActionError AuditAction = internal.ActionError
	// ActionFileAccess represents file system access operations.
	ActionFileAccess AuditAction = internal.ActionFileAccess
)

// AuditEvent represents a single audit log entry.
type AuditEvent = internal.Event

// AuditHandler defines the interface for audit log handlers.
type AuditHandler = internal.Handler

// JSONAuditHandler writes audit events as JSON to an io.Writer.
type JSONAuditHandler = internal.JSONHandler

// NewJSONAuditHandler creates a new JSONAuditHandler that writes audit events
// as JSON lines to the provided writer.
//
// OWNERSHIP: the handler takes ownership of w — Loader.Close (and
// YAMLDecoder.Close) close it, so pass a dedicated file handle, never a
// shared stream like os.Stdout/os.Stderr. The one-shot parse APIs
// (UnmarshalMapWithConfig, UnmarshalYAMLDocumentsWithConfig) never close it.
// MASKING: the Auditor masks event keys before delivery; events constructed
// directly and logged through Log bypass that masking and are written as-is.
//
// Example:
//
//	f, _ := os.OpenFile("audit.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
//	handler := env.NewJSONAuditHandler(f)
//	cfg := env.DefaultConfig()
//	cfg.ComponentConfig.AuditHandler = handler
//	cfg.ComponentConfig.AuditEnabled = true
//	loader, _ := env.New(cfg) // loader.Close() also closes f
func NewJSONAuditHandler(w io.Writer) *JSONAuditHandler {
	return internal.NewJSONHandler(w)
}

// LogAuditHandler writes audit events using the standard log package.
type LogAuditHandler = internal.LogHandler

// NewLogAuditHandler creates a new LogAuditHandler that writes audit events
// using the standard log package.
//
// MASKING: the Auditor masks event keys before delivery; events constructed
// directly and logged through Log bypass that masking and are written as-is.
//
// Example:
//
//	logger := log.New(os.Stderr, "[AUDIT] ", log.LstdFlags)
//	handler := env.NewLogAuditHandler(logger)
//	cfg.ComponentConfig.AuditHandler = handler
func NewLogAuditHandler(logger *log.Logger) *LogAuditHandler {
	return internal.NewLogHandler(logger)
}

// ChannelAuditHandler sends audit events to a channel.
type ChannelAuditHandler = internal.ChannelHandler

// NewChannelAuditHandler creates a new ChannelAuditHandler that sends audit events
// to the provided channel. The caller is responsible for managing the channel lifecycle.
//
// Example:
//
//	ch := make(chan env.AuditEvent, 100)
//	handler := env.NewChannelAuditHandler(ch)
//	go func() {
//	    for event := range ch {
//	        fmt.Println(event)
//	    }
//	}()
//
// Close-ordering hazard: the handler does not own ch and cannot observe the
// caller closing it, so a send racing an early close panics (send on a
// closed channel). Close ch only after the auditor/Loader using this handler
// is closed and no Log call can be in flight; keep a consumer draining for
// as long as the auditor is open (a full channel otherwise blocks Log — and
// with it Loader cleanup). For a handler-owned channel lifecycle use
// NewCloseableChannelHandler instead.
func NewChannelAuditHandler(ch chan<- AuditEvent) *ChannelAuditHandler {
	return internal.NewChannelHandler(ch)
}

// CloseableChannelHandler sends audit events to an owned channel with lifecycle management.
// Unlike ChannelAuditHandler which accepts an external channel, CloseableChannelHandler
// creates and owns its own buffered channel. Call Close() to shut down the handler and
// close the channel. Use Channel() to receive events.
type CloseableChannelHandler = internal.CloseableChannelHandler

// NewCloseableChannelHandler creates a new CloseableChannelHandler with a buffered
// channel of the specified size. The handler owns the channel and will close it
// when Close() is called.
//
// Example:
//
//	handler := env.NewCloseableChannelHandler(64)
//	defer handler.Close()
//	go func() {
//	    for event := range handler.Channel() {
//	        fmt.Println(event)
//	    }
//	}()
func NewCloseableChannelHandler(bufferSize int) *CloseableChannelHandler {
	return internal.NewCloseableChannelHandler(bufferSize)
}

// NopAuditHandler discards all audit events.
type NopAuditHandler = internal.NopHandler

// NewNopAuditHandler creates a new NopAuditHandler.
func NewNopAuditHandler() *NopAuditHandler {
	return internal.NewNopHandler()
}
