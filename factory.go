// Component factory for the env package.
//
// This file implements ComponentFactory which creates and manages shared components
// used by Loader and Parser. It provides a clean lifecycle for validator, auditor,
// and expander instances.
//
// The factory uses adapters (defined in adapters.go) to bridge between public interfaces
// and internal interfaces, allowing both built-in and custom components to work seamlessly.

package env

import (
	"io"
	"sync/atomic"

	"github.com/cybergodev/env/internal"
)

// ComponentFactory creates and manages shared components used by Loader and Parser.
// It provides a clean lifecycle for validator, auditor, and expander instances.
// ComponentFactory is safe for concurrent use.
type ComponentFactory struct {
	// Store interfaces; concrete type detection via type assertion when needed
	validator internal.KeyValidator
	auditor   internal.AuditLogger
	expander  internal.VariableExpander
	closed    atomic.Bool

	// Cached public-facing adapters (set once during construction)
	cachedValidator Validator
	cachedAuditor   FullAuditLogger
}

// Compile-time check that ComponentFactory implements io.Closer.
var _ io.Closer = (*ComponentFactory)(nil)

// Validator returns the validator component as a Validator interface.
func (f *ComponentFactory) Validator() Validator {
	if f == nil {
		return nil
	}
	return f.cachedValidator
}

// Auditor returns the audit logger component as FullAuditLogger.
func (f *ComponentFactory) Auditor() FullAuditLogger {
	if f == nil {
		return nil
	}
	return f.cachedAuditor
}

// Close releases resources held by the factory.
// After calling Close, the factory should not be used.
// Safe to call multiple times; subsequent calls return nil.
// This method is safe for concurrent use.
//
// The CAS is the whole synchronization: it guarantees single execution of the
// teardown. There is no Close-vs-use lock — component accessors keep
// returning the (now-closed) components afterwards.
func (f *ComponentFactory) Close() error {
	if f == nil {
		return nil
	}
	// Use CompareAndSwap for atomic transition from open to closed state.
	if !f.closed.CompareAndSwap(false, true) {
		return nil // Already closed
	}

	// Try to close if it implements io.Closer
	if c, ok := f.auditor.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// IsClosed returns true if the factory has been closed.
// This method is safe for concurrent use.
func (f *ComponentFactory) IsClosed() bool {
	if f == nil {
		return true
	}
	return f.closed.Load()
}

// Expander returns the expander as VariableExpander interface.
func (f *ComponentFactory) Expander() VariableExpander {
	if f == nil {
		return nil
	}
	// internal.VariableExpander is the canonical internal interface; the
	// root VariableExpander is an alias of it, so direct return works.
	return f.expander
}

// buildComponentFactoryWithFS creates a new ComponentFactory from the configuration
// using the provided FileSystem for environment variable lookup.
// If fs is nil, DefaultFileSystem is used.
// If custom components are provided in Config, they will be used instead of built-in ones.
func (c *Config) buildComponentFactoryWithFS(fs FileSystem) *ComponentFactory {
	// Use default file system if not provided; custom file systems are
	// wrapped for panic containment (SEC-003, see recovering.go). New passes
	// an already-wrapped fs; other callers (UnmarshalMapWithConfig, the test
	// helper) may pass a raw custom implementation, which is wrapped here so
	// the expander's captured lookup (fs.LookupEnv below) is contained too.
	if fs == nil {
		fs = resolveComponentFileSystem(c.FileSystem)
	} else if _, ok := fs.(*recoveringFileSystem); !ok {
		fs = &recoveringFileSystem{FileSystem: fs}
	}

	handler := c.AuditHandler
	if handler == nil {
		handler = internal.DefaultHandler()
	}

	lookup := fs.LookupEnv
	// SECURITY (SEC-03): in file-only scope the expander must not fall back
	// to the process environment — a less-trusted config file could
	// otherwise capture unrelated process secrets (${AWS_SECRET_...}) into
	// values that are later logged or persisted. A nil Lookup makes
	// NewExpander substitute an always-unset lookup; ExpandAllInMap still
	// resolves file-local variables from the parsed map before consulting it.
	if c.ExpansionScope == ExpansionFileOnly {
		lookup = nil
	}

	// Forbidden-key policy: with no customs, hand the validator the shared
	// prebuilt set (zero allocations — copying the blocklist slice and
	// rebuilding its map cost several KB on every construction, which the
	// one-shot parse APIs pay per call). Customs build a combined list and a
	// fresh set; the shared one is never written.
	forbiddenKeys := c.ForbiddenKeys
	forbiddenSet := defaultForbiddenSet
	if len(c.ForbiddenKeys) > 0 {
		combined := make([]string, 0, len(defaultForbiddenKeysSlice)+len(c.ForbiddenKeys))
		combined = append(combined, defaultForbiddenKeysSlice...)
		combined = append(combined, c.ForbiddenKeys...)
		forbiddenKeys = combined
		forbiddenSet = nil // NewValidator builds a private set from the combined slice
	}

	factory := &ComponentFactory{}

	// Use custom validator if provided, otherwise create default.
	// SEC-003: customs are wrapped for panic containment (see recovering.go)
	// — the wrapper preserves every optional capability the library probes.
	if c.CustomValidator != nil {
		factory.validator = newRecoveringValidator(c.CustomValidator)
	} else {
		factory.validator = internal.NewValidator(internal.ValidatorConfig{
			KeyPattern:     c.KeyPattern,
			AllowedKeys:    c.AllowedKeys,
			ForbiddenKeys:  forbiddenKeys,
			ForbiddenSet:   forbiddenSet,
			RequiredKeys:   c.RequiredKeys,
			MaxKeyLength:   c.MaxKeyLength,
			MaxValueLength: c.MaxValueLength,
			ValidateUTF8:   c.ValidateUTF8,
			IsSensitive:    IsSensitiveKey,
			MaskKey:        MaskKey,
			MaskSensitive:  MaskSensitiveInString,
		})
	}

	// Use custom auditor if provided, otherwise create default.
	// SEC-003: customs are wrapped for panic containment (see recovering.go);
	// the built-in *internal.Auditor already contains handler panics itself.
	if c.CustomAuditor != nil {
		// SEC-003 wrap + the construction-time AuditEnabled gate: without the
		// gate, the loader's ungated LogError calls (path/key/value validation
		// failures) reached a disabled custom auditor while success events were
		// suppressed by the loader's own checks — the two channels disagreed.
		factory.auditor = newRecoveringAuditLogger(c.CustomAuditor, c.AuditEnabled)
	} else {
		auditor := internal.NewAuditor(handler, IsSensitiveKey, MaskValue, c.AuditEnabled)
		// GEN-001 fail-closed auditing: arm the sticky failure latch so the
		// Loader can surface lost events at the end of top-level operations.
		auditor.SetFailClosed(c.AuditFailClosed)
		factory.auditor = auditor
	}

	// Use custom expander if provided, otherwise create default.
	// SEC-003: customs are wrapped for panic containment (see recovering.go).
	if c.CustomExpander != nil {
		factory.expander = &recoveringExpander{VariableExpander: c.CustomExpander}
	} else {
		factory.expander = internal.NewExpander(internal.ExpanderConfig{
			MaxDepth:   c.MaxExpansionDepth,
			Lookup:     lookup,
			Mode:       internal.ModeAll,
			KeyPattern: c.KeyPattern,
			// Bound expanded output to the configured value limit — raw
			// values are checked at parse time, but multi-reference
			// expansion can otherwise amplify far past it (GEN-001).
			MaxValueLength: c.MaxValueLength,
			// Bound the TOTAL keys of one expansion pass (including ':='
			// write-backs) to the configured variable ceiling, so MaxVariables
			// holds on the expanded result and not only on the source keys.
			MaxVariables: c.MaxVariables,
		})
	}

	// Pre-compute public-facing adapters once
	factory.cachedValidator = factory.buildValidatorAdapter()
	factory.cachedAuditor = factory.buildAuditorAdapter()

	return factory
}

// buildValidatorAdapter creates the public Validator adapter from the internal validator.
func (f *ComponentFactory) buildValidatorAdapter() Validator {
	switch v := f.validator.(type) {
	case Validator:
		return v
	default:
		return &validatorInterfaceWrapper{v}
	}
}

// buildAuditorAdapter creates the public FullAuditLogger view from the
// internal auditor. The built-in *internal.Auditor satisfies FullAuditLogger
// directly (AuditAction is an alias of internal.Action), so it is returned
// unwrapped; only minimal LogError-only auditors get wrapped.
func (f *ComponentFactory) buildAuditorAdapter() FullAuditLogger {
	switch a := f.auditor.(type) {
	case FullAuditLogger:
		return a
	default:
		return &auditorInterfaceWrapper{a}
	}
}
