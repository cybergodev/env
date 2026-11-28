package env

// Regression tests for the SEC-003 panic-containment wrappers (recovering.go):
// a panic inside any config-injected custom component (validator, expander,
// auditor, file system, registered parser) or struct-field (un)marshaler
// callback must surface as an error from the public API that invoked it —
// never crash the process. The capability-preservation tests pin that the
// wrappers are behavior-identical for components that do NOT panic.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// Panicking custom validator
// ============================================================================

type panickingValidator struct{}

func (panickingValidator) ValidateKey(string) error               { panic("validator boom") }
func (panickingValidator) ValidateValue(string) error             { panic("validator boom") }
func (panickingValidator) ValidateRequired(map[string]bool) error { panic("validator boom") }

func TestSEC003_PanickingCustomValidator(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Filenames = nil
	cfg.CustomValidator = panickingValidator{}

	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v (construction itself runs no validation)", err)
	}
	defer func() { _ = loader.Close() }() // best-effort cleanup

	if err := loader.Set("K", "v"); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Errorf("Set() with panicking validator: err = %v, want contained panic error", err)
	}
	if err := loader.Validate(); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Errorf("Validate() with panicking validator: err = %v, want contained panic error", err)
	}

	// The parse path validates each line through the same wrapper.
	parseCfg := DefaultConfig()
	parseCfg.CustomValidator = panickingValidator{}
	if _, err := UnmarshalMapWithConfig(parseCfg, "K=v\n"); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Errorf("UnmarshalMapWithConfig: err = %v, want contained panic error", err)
	}
}

// plainCustomValidator implements only the base Validator interface — no
// optional capabilities — so the wrapper's fallbacks are exercised.
type plainCustomValidator struct {
	keyErr      error
	requiredErr error
}

func (v *plainCustomValidator) ValidateKey(string) error   { return v.keyErr }
func (v *plainCustomValidator) ValidateValue(string) error { return nil }
func (v *plainCustomValidator) ValidateRequired(map[string]bool) error {
	return v.requiredErr
}

// capabilityValidator additionally implements the optional capabilities the
// library probes (ValidateSetKey, HasRequiredKeys), pinning that the wrapper
// forwards them.
type capabilityValidator struct {
	keyErr      error
	setKeyErr   error
	reqKeys     bool
	requiredErr error
}

func (v *capabilityValidator) ValidateKey(string) error   { return v.keyErr }
func (v *capabilityValidator) ValidateValue(string) error { return nil }
func (v *capabilityValidator) ValidateRequired(map[string]bool) error {
	return v.requiredErr
}
func (v *capabilityValidator) ValidateSetKey(string) error { return v.setKeyErr }
func (v *capabilityValidator) HasRequiredKeys() bool       { return v.reqKeys }

func TestSEC003_CustomValidatorCapabilitiesPreserved(t *testing.T) {
	newLoader := func(v Validator) *Loader {
		t.Helper()
		cfg := DefaultConfig()
		cfg.Filenames = nil
		cfg.CustomValidator = v
		loader, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		return loader
	}

	t.Run("ValidateSetKey forwarded over strict fallback", func(t *testing.T) {
		// setKeyErr=nil admits the key while ValidateKey would reject it —
		// success proves the optional capability is delegated, not fallen
		// back from.
		loader := newLoader(&capabilityValidator{keyErr: errors.New("strict nope")})
		defer func() { _ = loader.Close() }() // best-effort cleanup
		if err := loader.Set("a.b", "v"); err != nil {
			t.Errorf("Set(dotted) = %v, want nil (ValidateSetKey forwarded)", err)
		}
	})

	t.Run("ValidateSetKey absent falls back to ValidateKey", func(t *testing.T) {
		loader := newLoader(&plainCustomValidator{keyErr: errors.New("nope")})
		defer func() { _ = loader.Close() }() // best-effort cleanup
		if err := loader.Set("PLAIN", "v"); err == nil || !strings.Contains(err.Error(), "nope") {
			t.Errorf("Set(PLAIN) = %v, want the mock ValidateKey error via the fallback", err)
		}
	})

	t.Run("HasRequiredKeys=false skips the parse-time required check", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CustomValidator = &capabilityValidator{reqKeys: false, requiredErr: errors.New("missing")}
		cfg.RequiredKeys = []string{"MISSING_KEY"}
		if _, err := UnmarshalMapWithConfig(cfg, "K=v\n"); err != nil {
			t.Errorf("parse with HasRequiredKeys=false: err = %v, want nil (check skipped)", err)
		}
	})

	t.Run("HasRequiredKeys absent keeps the parse-time required check", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CustomValidator = &plainCustomValidator{requiredErr: errors.New("missing")}
		cfg.RequiredKeys = []string{"MISSING_KEY"}
		if _, err := UnmarshalMapWithConfig(cfg, "K=v\n"); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Errorf("parse with capability-less validator: err = %v, want ValidateRequired error", err)
		}
	})
}

// ============================================================================
// Panicking custom expander
// ============================================================================

type panickingExpander struct{}

func (panickingExpander) Expand(string) (string, error) { panic("expander boom") }

func TestSEC003_PanickingCustomExpander(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CustomExpander = panickingExpander{}
	cfg.ExpandVariables = true

	_, err := UnmarshalMapWithConfig(cfg, "A=${B}\nB=x\n")
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Errorf("UnmarshalMapWithConfig: err = %v, want contained panic error", err)
	}
}

// ============================================================================
// Panicking custom auditor
// ============================================================================

type panickingAuditor struct{}

func (a *panickingAuditor) LogError(AuditAction, string, string) error { panic("auditor boom") }
func (a *panickingAuditor) Log(AuditAction, string, string, bool) error {
	panic("auditor boom")
}
func (a *panickingAuditor) LogWithFile(AuditAction, string, string, string, bool) error {
	panic("auditor boom")
}
func (a *panickingAuditor) LogWithDuration(AuditAction, string, string, bool, time.Duration) error {
	panic("auditor boom")
}
func (a *panickingAuditor) Close() error { panic("auditor close boom") }

type panickingMinimalAuditor struct{}

func (panickingMinimalAuditor) LogError(AuditAction, string, string) error {
	panic("auditor boom")
}

func TestSEC003_PanickingCustomAuditor(t *testing.T) {
	// Auditing is best-effort on most paths (errors discarded with _ =), so
	// the contract here is: the operation completes without crashing, and
	// Close surfaces the contained panic from the custom auditor's Close.
	cfg := DefaultConfig()
	cfg.Filenames = nil
	cfg.AuditEnabled = true
	cfg.CustomAuditor = &panickingAuditor{}

	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if err := loader.Set("K", "v"); err != nil {
		t.Errorf("Set() = %v, want nil (audit failure must not fail the operation)", err)
	}
	if err := loader.Close(); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Errorf("Close() = %v, want contained panic from auditor Close", err)
	}

	// Minimal auditor (LogError only): the synthesized Log routes through the
	// recovered LogError, so an audited operation does not crash either, and
	// Close stays nil for a custom without io.Closer.
	minCfg := DefaultConfig()
	minCfg.Filenames = nil
	minCfg.AuditEnabled = true
	minCfg.CustomAuditor = panickingMinimalAuditor{}
	minLoader, err := New(minCfg)
	if err != nil {
		t.Fatalf("New(minimal) error = %v", err)
	}
	if err := minLoader.Set("K", "v"); err != nil {
		t.Errorf("Set(minimal) = %v, want nil", err)
	}
	if err := minLoader.Close(); err != nil {
		t.Errorf("Close(minimal) = %v, want nil (no io.Closer on the custom)", err)
	}
}

// takeFailureAuditor participates in AuditFailClosed through the wrapper:
// Log fails, TakeFailure reports the latched sentinel.
type takeFailureAuditor struct{ taken *bool }

func (a *takeFailureAuditor) LogError(AuditAction, string, string) error {
	return errors.New("log failed")
}
func (a *takeFailureAuditor) Log(AuditAction, string, string, bool) error {
	return errors.New("log failed")
}
func (a *takeFailureAuditor) LogWithFile(AuditAction, string, string, string, bool) error {
	return errors.New("log failed")
}
func (a *takeFailureAuditor) LogWithDuration(AuditAction, string, string, bool, time.Duration) error {
	return errors.New("log failed")
}
func (a *takeFailureAuditor) Close() error { return nil }
func (a *takeFailureAuditor) TakeFailure() error {
	*a.taken = true
	return errors.New("latched")
}

func TestSEC003_AuditorTakeFailureForwarded(t *testing.T) {
	taken := false
	cfg := DefaultConfig()
	cfg.Filenames = nil
	cfg.AuditEnabled = true
	cfg.AuditFailClosed = true
	cfg.CustomAuditor = &takeFailureAuditor{taken: &taken}

	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = loader.Close() }() // best-effort cleanup

	if err := loader.Set("K", "v"); !errors.Is(err, ErrAuditFailed) {
		t.Fatalf("Set() = %v, want ErrAuditFailed (TakeFailure forwarded)", err)
	}
	if !taken {
		t.Error("TakeFailure was not reached through the wrapper")
	}
}

// ============================================================================
// Panicking custom file system
// ============================================================================

// panicFS panics on selected operations; non-panicking storage lives in an
// env map (Setenv/LookupEnv) so the AutoApply paths can run to completion.
type panicFS struct {
	env           map[string]string
	panicOnOpen   bool
	panicOnLookup bool
	panicOnSet    bool
}

func (f *panicFS) Open(string) (File, error) {
	if f.panicOnOpen {
		panic("fs open boom")
	}
	return nil, os.ErrNotExist
}
func (f *panicFS) OpenFile(string, int, os.FileMode) (File, error) { return nil, os.ErrNotExist }
func (f *panicFS) Stat(string) (os.FileInfo, error)                { return nil, os.ErrNotExist }
func (f *panicFS) MkdirAll(string, os.FileMode) error              { return nil }
func (f *panicFS) Remove(string) error                             { return nil }
func (f *panicFS) Rename(string, string) error                     { return nil }
func (f *panicFS) Getenv(string) string                            { return "" }
func (f *panicFS) Setenv(key, value string) error {
	if f.panicOnSet {
		panic("fs setenv boom")
	}
	f.env[key] = value
	return nil
}
func (f *panicFS) Unsetenv(string) error { return nil }
func (f *panicFS) LookupEnv(key string) (string, bool) {
	if f.panicOnLookup {
		panic("fs lookup boom")
	}
	v, ok := f.env[key]
	return v, ok
}

func TestSEC003_PanickingCustomFileSystem(t *testing.T) {
	t.Run("Open panic becomes an error", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Filenames = []string{"x.env"}
		cfg.FileSystem = &panicFS{env: map[string]string{}, panicOnOpen: true}
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Errorf("New() = %v, want contained panic error", err)
		}
	})

	t.Run("Setenv panic becomes an error", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Filenames = nil
		cfg.AutoApply = true
		cfg.FileSystem = &panicFS{env: map[string]string{}, panicOnSet: true}
		loader, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		defer func() { _ = loader.Close() }() // best-effort cleanup
		if err := loader.Set("K", "v"); err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Errorf("Set() = %v, want contained panic error", err)
		}
	})

	t.Run("LookupEnv panic is contained to unset", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Filenames = nil
		cfg.AutoApply = true
		cfg.FileSystem = &panicFS{env: map[string]string{}, panicOnLookup: true}
		loader, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		defer func() { _ = loader.Close() }() // best-effort cleanup
		// Overwrite is on by DefaultConfig: the panicked lookup reads as
		// "unset" and the set proceeds.
		if err := loader.Set("K", "v"); err != nil {
			t.Errorf("Set() = %v, want nil (panicked lookup treated as unset)", err)
		}
	})

	t.Run("expansion lookup through custom FS is contained", func(t *testing.T) {
		// Regression (SEC-003 re-review): UnmarshalMapWithConfig hands the
		// custom FileSystem to the factory as a non-nil parameter, which
		// previously bypassed the wrap branch — the expander's captured
		// fs.LookupEnv was raw, and a panic escaped through the public API.
		// ${MISSING} is absent from the parsed map, so expansion must consult
		// the (panicking) external lookup.
		cfg := DefaultConfig()
		cfg.FileSystem = &panicFS{env: map[string]string{}, panicOnLookup: true}
		cfg.ExpansionScope = ExpansionFileThenProcess
		cfg.ExpandVariables = true
		m, err := UnmarshalMapWithConfig(cfg, "A=${MISSING}\n")
		if err != nil {
			t.Fatalf("UnmarshalMapWithConfig: err = %v, want nil (lookup panic contained)", err)
		}
		if got := m["A"]; got != "" {
			t.Errorf("A = %q, want empty (panicked lookup treated as unset)", got)
		}
	})

	t.Run("DefaultFileSystem knob is contained", func(t *testing.T) {
		// The knob is documented as user-replaceable at init; a custom
		// implementation that panics must not crash Load (nil cfg.FileSystem
		// resolves to the knob).
		orig := DefaultFileSystem
		DefaultFileSystem = &panicFS{env: map[string]string{}, panicOnOpen: true}
		defer func() { DefaultFileSystem = orig }()

		cfg := DefaultConfig()
		cfg.Filenames = []string{"x.env"}
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Errorf("New() via DefaultFileSystem knob = %v, want contained panic error", err)
		}
	})
}

// ============================================================================
// Panicking custom parser
// ============================================================================

type panickingParser struct{}

func (panickingParser) Parse(reader io.Reader, _ string) (map[string]string, error) {
	panic("parser boom")
}

func TestSEC003_PanickingCustomParser(t *testing.T) {
	// FormatAuto is the documented route for custom parsers in file loading:
	// DetectFormat returns it for unknown extensions.
	if err := RegisterParser(FormatAuto, func(cfg Config, factory *ComponentFactory) (EnvParser, error) {
		return panickingParser{}, nil
	}); err != nil {
		t.Fatalf("RegisterParser(FormatAuto) error = %v", err)
	}
	defer func() {
		globalParserRegistry.mu.Lock()
		delete(globalParserRegistry.factories, FormatAuto)
		globalParserRegistry.mu.Unlock()
	}()

	fs := newTestFileSystem()
	fs.files["data.custom"] = "K=v\n"

	cfg := DefaultConfig()
	cfg.Filenames = []string{"data.custom"}
	cfg.FileSystem = fs
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Errorf("New() with panicking parser: err = %v, want contained panic error", err)
	}
}

// ============================================================================
// Panicking struct-field / target (un)marshaler callbacks
// ============================================================================

type boomTextUnmarshaler struct{}

func (boomTextUnmarshaler) UnmarshalText([]byte) error { panic("unmarshaltext boom") }

type boomTextMarshaler struct{}

func (boomTextMarshaler) MarshalText() ([]byte, error) { panic("marshaltext boom") }

// boomJSONMarshaler is a non-struct kind: a struct{} implementing only
// json.Marshaler would be walked as an (empty) struct by marshalStruct and
// never reach valueToString's json.Marshaler probe.
type boomJSONMarshaler int

func (boomJSONMarshaler) MarshalJSON() ([]byte, error) { panic("marshaljson boom") }

type boomUnmarshalEnv struct{}

func (boomUnmarshalEnv) UnmarshalEnv(map[string]string) error { panic("unmarshaleenv boom") }

func TestSEC003_PanickingMarshalerCallbacks(t *testing.T) {
	t.Run("UnmarshalText", func(t *testing.T) {
		var target struct {
			F boomTextUnmarshaler `env:"K"`
		}
		if err := UnmarshalInto(map[string]string{"K": "v"}, &target); err == nil ||
			!strings.Contains(err.Error(), "panicked") {
			t.Errorf("UnmarshalInto: err = %v, want contained panic error", err)
		}
	})

	t.Run("MarshalText", func(t *testing.T) {
		_, err := MarshalStruct(struct {
			F boomTextMarshaler `env:"K"`
		}{})
		if err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Errorf("MarshalStruct: err = %v, want contained panic error", err)
		}
	})

	t.Run("MarshalJSON", func(t *testing.T) {
		_, err := Marshal(struct {
			F boomJSONMarshaler `env:"K"`
		}{})
		if err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Errorf("Marshal: err = %v, want contained panic error", err)
		}
	})

	t.Run("UnmarshalEnv", func(t *testing.T) {
		if err := UnmarshalInto(map[string]string{"K": "v"}, &boomUnmarshalEnv{}); err == nil ||
			!strings.Contains(err.Error(), "panicked") {
			t.Errorf("UnmarshalInto(Unmarshaler): err = %v, want contained panic error", err)
		}
	})
}

// ============================================================================
// Wrapper-surface coverage: every method of every wrapper, delegation and
// containment. The tests above drive the wrappers through public API paths,
// which exercises only the methods those paths happen to call; these probe
// the remaining methods directly so a wrapper fallback or containment branch
// cannot regress silently.
// ============================================================================

// probeFS implements the full FileSystem surface; guard panics on exactly
// the method named by panicOn ("" = healthy for all) and records calls so
// delegation assertions can verify the wrapped component was reached.
type probeFS struct {
	panicOn string
	calls   []string
}

func (f *probeFS) guard(method string) {
	f.calls = append(f.calls, method)
	if f.panicOn == method {
		panic("fs boom on " + method)
	}
}

func (f *probeFS) Open(string) (File, error) {
	f.guard("Open")
	return &probeFile{}, nil
}

func (f *probeFS) OpenFile(string, int, os.FileMode) (File, error) {
	f.guard("OpenFile")
	return &probeFile{}, nil
}

func (f *probeFS) Stat(string) (os.FileInfo, error) {
	f.guard("Stat")
	return nil, nil
}

func (f *probeFS) MkdirAll(string, os.FileMode) error { f.guard("MkdirAll"); return nil }
func (f *probeFS) Remove(string) error                { f.guard("Remove"); return nil }
func (f *probeFS) Rename(string, string) error        { f.guard("Rename"); return nil }
func (f *probeFS) Getenv(string) string {
	f.guard("Getenv")
	return "V"
}

func (f *probeFS) Setenv(string, string) error { f.guard("Setenv"); return nil }
func (f *probeFS) Unsetenv(string) error       { f.guard("Unsetenv"); return nil }
func (f *probeFS) LookupEnv(string) (string, bool) {
	f.guard("LookupEnv")
	return "V", true
}

// probeFile implements the full File surface with the same panicOn switch.
type probeFile struct {
	panicOn string
	buf     bytes.Buffer
}

func (f *probeFile) guard(method string) {
	if f.panicOn == method {
		panic("file boom on " + method)
	}
}

func (f *probeFile) Read(p []byte) (int, error) {
	f.guard("Read")
	return copy(p, "data"), nil
}

func (f *probeFile) Write(p []byte) (int, error) {
	f.guard("Write")
	return f.buf.Write(p)
}

func (f *probeFile) Close() error               { f.guard("Close"); return nil }
func (f *probeFile) Stat() (os.FileInfo, error) { f.guard("Stat"); return nil, nil }
func (f *probeFile) Sync() error                { f.guard("Sync"); return nil }

// TestSEC003_RecoveringFileSystem_Surface drives every error-channel method
// of the FileSystem wrapper twice: healthy delegation (canned result, the
// returned File re-wrapped) and panic containment (a *SecurityError-free
// error naming the component, never a crash).
func TestSEC003_RecoveringFileSystem_Surface(t *testing.T) {
	// everyFile asserts the method returned a wrapped File, pinning that the
	// wrapper keeps containing panics from the returned file's own methods.
	everyFile := func(f File) error {
		if f == nil {
			return errors.New("file = nil")
		}
		if _, ok := f.(*recoveringFile); !ok {
			return fmt.Errorf("file = %T, want *recoveringFile", f)
		}
		return nil
	}

	tests := []struct {
		method string
		// healthy runs the method on a healthy wrapper; returned errors fail
		// the test.
		healthy func(fs *recoveringFileSystem) error
		// contained runs the same method against the panicking probe and must
		// return an error naming the component and reporting the panic.
		contained func(fs *recoveringFileSystem) error
	}{
		{
			"Open",
			func(fs *recoveringFileSystem) error {
				f, err := fs.Open("x.env")
				if err != nil {
					return err
				}
				return everyFile(f)
			},
			func(fs *recoveringFileSystem) error { _, err := fs.Open("x.env"); return err },
		},
		{
			"OpenFile",
			func(fs *recoveringFileSystem) error {
				f, err := fs.OpenFile("x.env", os.O_RDONLY, 0o644)
				if err != nil {
					return err
				}
				return everyFile(f)
			},
			func(fs *recoveringFileSystem) error { _, err := fs.OpenFile("x.env", os.O_RDONLY, 0o644); return err },
		},
		{
			"Stat",
			func(fs *recoveringFileSystem) error { _, err := fs.Stat("x.env"); return err },
			func(fs *recoveringFileSystem) error { _, err := fs.Stat("x.env"); return err },
		},
		{
			"MkdirAll",
			func(fs *recoveringFileSystem) error { return fs.MkdirAll("d", 0o755) },
			func(fs *recoveringFileSystem) error { return fs.MkdirAll("d", 0o755) },
		},
		{
			"Remove",
			func(fs *recoveringFileSystem) error { return fs.Remove("x.env") },
			func(fs *recoveringFileSystem) error { return fs.Remove("x.env") },
		},
		{
			"Rename",
			func(fs *recoveringFileSystem) error { return fs.Rename("a", "b") },
			func(fs *recoveringFileSystem) error { return fs.Rename("a", "b") },
		},
		{
			"Setenv",
			func(fs *recoveringFileSystem) error { return fs.Setenv("K", "v") },
			func(fs *recoveringFileSystem) error { return fs.Setenv("K", "v") },
		},
		{
			"Unsetenv",
			func(fs *recoveringFileSystem) error { return fs.Unsetenv("K") },
			func(fs *recoveringFileSystem) error { return fs.Unsetenv("K") },
		},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			w := resolveComponentFileSystem(&probeFS{}).(*recoveringFileSystem)
			if err := tt.healthy(w); err != nil {
				t.Errorf("healthy %s: %v", tt.method, err)
			}

			wp := resolveComponentFileSystem(&probeFS{panicOn: tt.method}).(*recoveringFileSystem)
			err := tt.contained(wp)
			if err == nil {
				t.Fatalf("panicking %s: err = nil, want contained panic error", tt.method)
			}
			if !strings.Contains(err.Error(), "panicked") || !strings.Contains(err.Error(), "custom file system "+tt.method) {
				t.Errorf("panicking %s: err = %v, want contained error naming the component", tt.method, err)
			}
		})
	}

	// Error-free probes: contained to the fail-soft answer instead of an
	// error (no channel exists).
	t.Run("Getenv panic contained to empty", func(t *testing.T) {
		w := resolveComponentFileSystem(&probeFS{panicOn: "Getenv"}).(*recoveringFileSystem)
		if v := w.Getenv("K"); v != "" {
			t.Errorf("Getenv() = %q, want empty (panicked probe fail-soft)", v)
		}
	})
	t.Run("LookupEnv panic contained to unset", func(t *testing.T) {
		w := resolveComponentFileSystem(&probeFS{panicOn: "LookupEnv"}).(*recoveringFileSystem)
		v, ok := w.LookupEnv("K")
		if v != "" || ok {
			t.Errorf("LookupEnv() = (%q, %v), want (\"\", false)", v, ok)
		}
	})
	t.Run("healthy delegation reaches the component", func(t *testing.T) {
		probe := &probeFS{}
		w := resolveComponentFileSystem(probe).(*recoveringFileSystem)
		_ = w.Setenv("K", "v")
		if got := w.Getenv("K"); got != "V" {
			t.Errorf("Getenv() = %q, want the probe's canned \"V\"", got)
		}
		if len(probe.calls) != 2 || probe.calls[0] != "Setenv" || probe.calls[1] != "Getenv" {
			t.Errorf("calls = %v, want [Setenv Getenv]", probe.calls)
		}
	})
}

// TestSEC003_RecoveringFile_Surface drives every File-wrapper method with the
// same healthy/panicking pairing.
func TestSEC003_RecoveringFile_Surface(t *testing.T) {
	tests := []struct {
		method    string
		healthy   func(f *recoveringFile) error
		contained func(f *recoveringFile) error
	}{
		{
			"Read",
			func(f *recoveringFile) error {
				buf := make([]byte, 8)
				n, err := f.Read(buf)
				if err != nil {
					return err
				}
				if string(buf[:n]) != "data" {
					return fmt.Errorf("read %q, want \"data\"", buf[:n])
				}
				return nil
			},
			func(f *recoveringFile) error { _, err := f.Read(make([]byte, 8)); return err },
		},
		{
			"Write",
			func(f *recoveringFile) error {
				n, err := f.Write([]byte("x"))
				if err != nil {
					return err
				}
				if n != 1 {
					return fmt.Errorf("wrote %d bytes, want 1", n)
				}
				return nil
			},
			func(f *recoveringFile) error { _, err := f.Write([]byte("x")); return err },
		},
		{
			"Close",
			func(f *recoveringFile) error { return f.Close() },
			func(f *recoveringFile) error { return f.Close() },
		},
		{
			"Stat",
			func(f *recoveringFile) error { _, err := f.Stat(); return err },
			func(f *recoveringFile) error { _, err := f.Stat(); return err },
		},
		{
			"Sync",
			func(f *recoveringFile) error { return f.Sync() },
			func(f *recoveringFile) error { return f.Sync() },
		},
	}

	for _, tt := range tests {
		t.Run(tt.method, func(t *testing.T) {
			w := &recoveringFile{File: &probeFile{}}
			if err := tt.healthy(w); err != nil {
				t.Errorf("healthy %s: %v", tt.method, err)
			}

			wp := &recoveringFile{File: &probeFile{panicOn: tt.method}}
			err := tt.contained(wp)
			if err == nil {
				t.Fatalf("panicking %s: err = nil, want contained panic error", tt.method)
			}
			if !strings.Contains(err.Error(), "panicked") || !strings.Contains(err.Error(), "custom file "+tt.method) {
				t.Errorf("panicking %s: err = %v, want contained error naming the component", tt.method, err)
			}
		})
	}
}

// capabilityProbeValidator implements the base Validator plus every optional
// capability, each independently switchable to fail or panic, so one table
// covers the wrapper's fallback, forwarding, and containment branches.
type capabilityProbeValidator struct {
	basicErr    error
	basicPanic  bool
	policyErr   error
	policyPanic bool
	reqKeys     bool
	reqPanic    bool
	keyErr      error
	setKeyErr   error
	setKeyPanic bool
}

func (v *capabilityProbeValidator) ValidateKey(string) error { return v.keyErr }
func (v *capabilityProbeValidator) ValidateValue(string) error {
	return nil
}
func (v *capabilityProbeValidator) ValidateRequired(map[string]bool) error { return nil }
func (v *capabilityProbeValidator) ValidateSetKey(string) error {
	if v.setKeyPanic {
		panic("validator boom")
	}
	return v.setKeyErr
}
func (v *capabilityProbeValidator) ValidateValueBasic(string) error {
	if v.basicPanic {
		panic("validator boom")
	}
	return v.basicErr
}
func (v *capabilityProbeValidator) HasRequiredKeys() bool {
	if v.reqPanic {
		panic("validator boom")
	}
	return v.reqKeys
}
func (v *capabilityProbeValidator) ValidateKeyPolicy(string) error {
	if v.policyPanic {
		panic("validator boom")
	}
	return v.policyErr
}

// valuePanicValidator panics only in ValidateValue.
type valuePanicValidator struct{}

func (valuePanicValidator) ValidateKey(string) error               { return nil }
func (valuePanicValidator) ValidateValue(string) error             { panic("validator boom") }
func (valuePanicValidator) ValidateRequired(map[string]bool) error { return nil }

func TestSEC003_RecoveringValidator_CapabilityMatrix(t *testing.T) {
	// plain has NO optional capabilities: every wrapper method must take its
	// documented fallback.
	plain := newRecoveringValidator(&plainCustomValidator{keyErr: errors.New("nope")})

	if err := plain.ValidateValueBasic("v"); err != nil {
		t.Errorf("capability-less ValidateValueBasic = %v, want nil (skip)", err)
	}
	if err := plain.ValidateKeyPolicy("K"); err != nil {
		t.Errorf("capability-less ValidateKeyPolicy = %v, want nil (skip)", err)
	}
	if !plain.HasRequiredKeys() {
		t.Error("capability-less HasRequiredKeys = false, want true (conservative default)")
	}
	if err := plain.ValidateSetKey("K"); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("capability-less ValidateSetKey = %v, want the ValidateKey fallback error", err)
	}

	// ValidateValue's own panic branch (public-API tests only panic
	// ValidateKey above).
	valuePanic := newRecoveringValidator(valuePanicValidator{})
	if err := valuePanic.ValidateValue("v"); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Errorf("panicking ValidateValue = %v, want contained panic error", err)
	}

	// capabilities probes each wrapper method with two capability-bearing
	// validators: one returning its own error (forwarding pinned) and one
	// panicking (containment pinned).
	capabilities := []struct {
		name    string
		probe   func(v *capabilityProbeValidator) error
		forward *capabilityProbeValidator
		panics  *capabilityProbeValidator
	}{
		{
			"ValidateValueBasic",
			func(v *capabilityProbeValidator) error { return newRecoveringValidator(v).ValidateValueBasic("v") },
			&capabilityProbeValidator{basicErr: errors.New("basic nope")},
			&capabilityProbeValidator{basicPanic: true},
		},
		{
			"ValidateKeyPolicy",
			func(v *capabilityProbeValidator) error { return newRecoveringValidator(v).ValidateKeyPolicy("K") },
			&capabilityProbeValidator{policyErr: errors.New("policy nope")},
			&capabilityProbeValidator{policyPanic: true},
		},
		{
			"ValidateSetKey",
			func(v *capabilityProbeValidator) error { return newRecoveringValidator(v).ValidateSetKey("K") },
			&capabilityProbeValidator{setKeyErr: errors.New("setkey nope")},
			&capabilityProbeValidator{setKeyPanic: true},
		},
	}

	for _, tt := range capabilities {
		t.Run(tt.name+" forwards", func(t *testing.T) {
			err := tt.probe(tt.forward)
			if err == nil || !strings.Contains(err.Error(), "nope") {
				t.Errorf("%s = %v, want the capability's own error forwarded", tt.name, err)
			}
		})
		t.Run(tt.name+" panic contained", func(t *testing.T) {
			err := tt.probe(tt.panics)
			if err == nil || !strings.Contains(err.Error(), "panicked") {
				t.Errorf("%s = %v, want contained panic error", tt.name, err)
			}
		})
	}

	t.Run("HasRequiredKeys forwards", func(t *testing.T) {
		w := newRecoveringValidator(&capabilityProbeValidator{reqKeys: false})
		if w.HasRequiredKeys() {
			t.Error("HasRequiredKeys() = true, want the capability's false forwarded")
		}
	})
	t.Run("HasRequiredKeys panic fail-closed to true", func(t *testing.T) {
		w := newRecoveringValidator(&capabilityProbeValidator{reqPanic: true})
		if !w.HasRequiredKeys() {
			t.Error("panicking HasRequiredKeys() = false, want fail-closed true")
		}
	})
}

// recordingAuditor is a healthy FullAuditLogger + TakeFailure; counters let
// delegation assertions verify each wrapper method reached the component.
type surfaceAuditor struct {
	logErrs, logs, logFiles, logDurs, closes, takes int
	takeErr                                         error
}

func (a *surfaceAuditor) LogError(AuditAction, string, string) error {
	a.logErrs++
	return nil
}
func (a *surfaceAuditor) Log(AuditAction, string, string, bool) error {
	a.logs++
	return nil
}
func (a *surfaceAuditor) LogWithFile(AuditAction, string, string, string, bool) error {
	a.logFiles++
	return nil
}
func (a *surfaceAuditor) LogWithDuration(AuditAction, string, string, bool, time.Duration) error {
	a.logDurs++
	return nil
}
func (a *surfaceAuditor) Close() error { a.closes++; return nil }
func (a *surfaceAuditor) TakeFailure() error {
	a.takes++
	return a.takeErr
}

func TestSEC003_RecoveringAuditLogger_Surface(t *testing.T) {
	t.Run("full auditor delegates every method", func(t *testing.T) {
		mock := &surfaceAuditor{}
		w := newRecoveringAuditLogger(mock)

		if err := w.Log(ActionSet, "K", "r", true); err != nil || mock.logs != 1 {
			t.Errorf("Log: err = %v, logs = %d, want delegation", err, mock.logs)
		}
		if err := w.LogWithFile(ActionSet, "K", "f.env", "r", true); err != nil || mock.logFiles != 1 {
			t.Errorf("LogWithFile: err = %v, logFiles = %d, want delegation", err, mock.logFiles)
		}
		if err := w.LogWithDuration(ActionSet, "K", "r", true, time.Second); err != nil || mock.logDurs != 1 {
			t.Errorf("LogWithDuration: err = %v, logDurs = %d, want delegation", err, mock.logDurs)
		}
		if err := w.LogError(ActionSet, "K", "r"); err != nil || mock.logErrs != 1 {
			t.Errorf("LogError: err = %v, logErrs = %d, want delegation", err, mock.logErrs)
		}
		if err := w.Close(); err != nil || mock.closes != 1 {
			t.Errorf("Close: err = %v, closes = %d, want delegation", err, mock.closes)
		}
		takeErr := errors.New("latched")
		mock.takeErr = takeErr
		if err := w.TakeFailure(); !errors.Is(err, takeErr) || mock.takes != 1 {
			t.Errorf("TakeFailure: err = %v, takes = %d, want forwarded", err, mock.takes)
		}
	})

	t.Run("minimal auditor synthesizes the extended methods", func(t *testing.T) {
		mock := &minimalOnlyAuditor{}
		w := newRecoveringAuditLogger(mock)

		// The synthesized Log routes through the wrapper's contained LogError,
		// which counts as logErrs on the mock — NOT as a direct Log call.
		if err := w.Log(ActionSet, "K", "r", true); err != nil {
			t.Errorf("synthesized Log: err = %v, want nil", err)
		}
		if mock.logErrs != 1 {
			t.Errorf("after synthesized Log: logErrs = %d, want routed via LogError", mock.logErrs)
		}
		if err := w.LogWithFile(ActionSet, "K", "f.env", "r", true); err != nil || mock.logErrs != 2 {
			t.Errorf("synthesized LogWithFile: err = %v, logErrs = %d", err, mock.logErrs)
		}
		if err := w.LogWithDuration(ActionSet, "K", "r", true, time.Second); err != nil || mock.logErrs != 3 {
			t.Errorf("synthesized LogWithDuration: err = %v, logErrs = %d", err, mock.logErrs)
		}
		if err := w.Close(); err != nil {
			t.Errorf("Close on custom without io.Closer = %v, want nil", err)
		}
		if err := w.TakeFailure(); err != nil {
			t.Errorf("TakeFailure on custom without the capability = %v, want nil", err)
		}
	})

	// The full panicking auditor from the public-API tests above is driven
	// method-by-method here, pinning each wrapper method's containment.
	full := &panickingAuditor{}
	w := newRecoveringAuditLogger(full)

	t.Run("panicking full auditor contained per method", func(t *testing.T) {
		calls := []struct {
			name string
			run  func() error
		}{
			{"LogError", func() error { return w.LogError(ActionSet, "K", "r") }},
			{"Log", func() error { return w.Log(ActionSet, "K", "r", true) }},
			{"LogWithFile", func() error { return w.LogWithFile(ActionSet, "K", "f.env", "r", true) }},
			{"LogWithDuration", func() error { return w.LogWithDuration(ActionSet, "K", "r", true, time.Second) }},
			{"Close", func() error { return w.Close() }},
		}
		for _, call := range calls {
			err := call.run()
			if err == nil || !strings.Contains(err.Error(), "panicked") || !strings.Contains(err.Error(), "custom auditor "+call.name) {
				t.Errorf("%s: err = %v, want contained error naming the component", call.name, err)
			}
		}
	})

	t.Run("TakeFailure panic contained", func(t *testing.T) {
		boom := &panickingTakeFailureAuditor{}
		wt := newRecoveringAuditLogger(boom)
		if err := wt.TakeFailure(); err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Errorf("TakeFailure: err = %v, want contained panic error", err)
		}
	})
}

// panickingTakeFailureAuditor is capability-complete enough for the wrapper
// to probe TakeFailure, which then panics.
type panickingTakeFailureAuditor struct{ panickingAuditor }

func (panickingTakeFailureAuditor) TakeFailure() error { panic("auditor boom") }

// minimalOnlyAuditor implements only AuditLogger, so the wrapper takes the
// synthesized-Log path for the extended methods.
type minimalOnlyAuditor struct{ logErrs int }

func (a *minimalOnlyAuditor) LogError(AuditAction, string, string) error {
	a.logErrs++
	return nil
}

// closingParser records Close; parseAllParser additionally implements the
// multi-document capability, with an optional panic switch.
type capabilityClosingParser struct {
	closed   bool
	parseErr error
}

func (p *capabilityClosingParser) Parse(io.Reader, string) (map[string]string, error) {
	if p.parseErr != nil {
		return nil, p.parseErr
	}
	return map[string]string{"K": "v"}, nil
}
func (p *capabilityClosingParser) Close() error {
	p.closed = true
	return nil
}

type parseAllParser struct {
	panicOnParseAll bool
	closePanic      bool
}

func (p *parseAllParser) Parse(io.Reader, string) (map[string]string, error) {
	return map[string]string{"K": "v"}, nil
}

func (p *parseAllParser) Close() error {
	if p.closePanic {
		panic("parser boom")
	}
	return nil
}

func (p *parseAllParser) ParseAll(io.Reader, string) ([]map[string]string, error) {
	if p.panicOnParseAll {
		panic("parser boom")
	}
	return []map[string]string{{"A": "1"}, {"B": "2"}}, nil
}

func TestSEC003_RecoveringParser_ParseAllAndClose(t *testing.T) {
	t.Run("capability-less ParseAll falls back to one-document Parse", func(t *testing.T) {
		w := newRecoveringParser(&capabilityClosingParser{})
		docs, err := w.ParseAll(strings.NewReader("K=v\n"), "x.env")
		if err != nil {
			t.Fatalf("ParseAll: err = %v", err)
		}
		if len(docs) != 1 || docs[0]["K"] != "v" {
			t.Errorf("ParseAll = %v, want the single Parse result wrapped once", docs)
		}
	})

	t.Run("capability-less ParseAll propagates the Parse error", func(t *testing.T) {
		parseErr := errors.New("parse nope")
		w := newRecoveringParser(&capabilityClosingParser{parseErr: parseErr})
		if _, err := w.ParseAll(strings.NewReader(""), "x.env"); !errors.Is(err, parseErr) {
			t.Errorf("ParseAll: err = %v, want the fallback Parse error propagated", err)
		}
	})

	t.Run("capability ParseAll delegates", func(t *testing.T) {
		w := newRecoveringParser(&parseAllParser{})
		docs, err := w.ParseAll(strings.NewReader(""), "x.env")
		if err != nil {
			t.Fatalf("ParseAll: err = %v", err)
		}
		if len(docs) != 2 {
			t.Errorf("ParseAll = %d docs, want the capability's two (delegated, not fallen back)", len(docs))
		}
	})

	t.Run("capability ParseAll panic contained", func(t *testing.T) {
		w := newRecoveringParser(&parseAllParser{panicOnParseAll: true})
		if _, err := w.ParseAll(strings.NewReader(""), "x.env"); err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Errorf("ParseAll: err = %v, want contained panic error", err)
		}
	})

	t.Run("Close forwards, contained, and no-ops without io.Closer", func(t *testing.T) {
		mock := &capabilityClosingParser{}
		w := newRecoveringParser(mock)
		if err := w.Close(); err != nil || !mock.closed {
			t.Errorf("Close: err = %v, closed = %v, want forwarded", err, mock.closed)
		}
		if err := newRecoveringParser(&parseAllParser{closePanic: true}).Close(); err == nil ||
			!strings.Contains(err.Error(), "panicked") {
			t.Errorf("panicking Close: err = %v, want contained panic error", err)
		}
		if err := newRecoveringParser(panickingParser{}).Close(); err != nil {
			t.Errorf("Close on parser without io.Closer = %v, want nil", err)
		}
	})
}

// TestSEC003_RecoveringFileNormalPath pins that the wrappers are transparent
// for working custom components: the loader reads through the wrapped
// FileSystem and File and produces the expected value end to end.
func TestSEC003_RecoveringFileNormalPath(t *testing.T) {
	fs := newTestFileSystem()
	fs.files["ok.env"] = "KEY=value\n"

	cfg := DefaultConfig()
	cfg.Filenames = []string{"ok.env"}
	cfg.FileSystem = fs

	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = loader.Close() }() // best-effort cleanup

	if v, ok := loader.Lookup("KEY"); !ok || v != "value" {
		t.Errorf("Lookup(KEY) = (%q, %v), want (\"value\", true)", v, ok)
	}
}

// ============================================================================
// Fail-Closed Auditing (GEN-001)
// (merged from the former audit_failclosed_test.go — same containment/
// robustness theme as the SEC-003 wrapper tests above)
// ============================================================================

// ============================================================================
// Fail-Closed Auditing (GEN-001)
// ============================================================================

// failingAuditHandler is an AuditHandler whose Log always fails, standing in
// for a broken audit pipeline (full disk, closed writer, ...).
type failingAuditHandler struct {
	calls int
}

func (h *failingAuditHandler) Log(event AuditEvent) error {
	h.calls++
	return errors.New("disk full")
}

func (h *failingAuditHandler) Close() error { return nil }

// newFailClosedLoader builds a loader over an in-memory file system with
// auditing enabled and the given AuditFailClosed setting; mutate installs
// the handler or CustomAuditor under test (nil for a failingAuditHandler,
// the shape the helper was originally built around).
func newFailClosedLoader(t *testing.T, failClosed bool, mutate func(*Config)) *Loader {
	t.Helper()
	fs := newTestFileSystem()
	fs.files["audit.env"] = "AUDIT_KEY=1\n"
	cfg := DefaultConfig()
	cfg.FileSystem = fs
	cfg.Filenames = nil // don't auto-load
	cfg.AuditEnabled = true
	cfg.AuditFailClosed = failClosed
	if mutate != nil {
		mutate(&cfg)
	} else {
		cfg.AuditHandler = &failingAuditHandler{}
	}
	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return loader
}

// TestAuditFailClosed_LoadFiles verifies that a lost audit event fails the
// operation that emitted it when AuditFailClosed is set, and that the
// default stays fail-open (the load succeeds, the loss is only observable
// via the handler).
func TestAuditFailClosed_LoadFiles(t *testing.T) {
	t.Run("fail-closed surfaces the lost event", func(t *testing.T) {
		handler := &failingAuditHandler{}
		loader := newFailClosedLoader(t, true, func(c *Config) { c.AuditHandler = handler })
		defer func() { _ = loader.Close() }() // best-effort cleanup

		err := loader.LoadFiles("audit.env")
		if !errors.Is(err, ErrAuditFailed) {
			t.Fatalf("LoadFiles() error = %v, want ErrAuditFailed", err)
		}
		if handler.calls == 0 {
			t.Error("audit handler was never invoked")
		}
	})

	t.Run("default is fail-open", func(t *testing.T) {
		handler := &failingAuditHandler{}
		loader := newFailClosedLoader(t, false, func(c *Config) { c.AuditHandler = handler })
		defer func() { _ = loader.Close() }() // best-effort cleanup

		if err := loader.LoadFiles("audit.env"); err != nil {
			t.Fatalf("LoadFiles() error = %v, want nil (fail-open default)", err)
		}
		if handler.calls == 0 {
			t.Error("audit handler was never invoked")
		}
	})
}

// TestAuditFailClosed_SetAndApply verify the remaining top-level mutating
// operations carry the same check.
func TestAuditFailClosed_SetAndApply(t *testing.T) {
	t.Run("Set", func(t *testing.T) {
		handler := &failingAuditHandler{}
		loader := newFailClosedLoader(t, true, func(c *Config) { c.AuditHandler = handler })
		defer func() { _ = loader.Close() }() // best-effort cleanup

		if err := loader.Set("SOME_KEY", "value"); !errors.Is(err, ErrAuditFailed) {
			t.Fatalf("Set() error = %v, want ErrAuditFailed", err)
		}
	})

	t.Run("Apply", func(t *testing.T) {
		handler := &failingAuditHandler{}
		loader := newFailClosedLoader(t, true, func(c *Config) { c.AuditHandler = handler })
		defer func() { _ = loader.Close() }() // best-effort cleanup

		// Store a variable through the internal setter (whose audit event
		// is latched but deliberately not checked) so Apply has a variable
		// to emit an audit event for.
		if err := loader.set("SOME_KEY", "value"); err != nil {
			t.Fatalf("set() error = %v", err)
		}
		if err := loader.Apply(); !errors.Is(err, ErrAuditFailed) {
			t.Fatalf("Apply() error = %v, want ErrAuditFailed", err)
		}
	})
}

// TestCloseableChannelHandler_DroppedEvents pins the GEN-001 drop counter: a
// buffered handler with no consumer counts every event it discards, and the
// count survives Close.
func TestCloseableChannelHandler_DroppedEvents(t *testing.T) {
	handler := NewCloseableChannelHandler(1)
	// Fill the single buffer slot plus two overflow events. Errors are
	// deliberately discarded: the counter is the observable.
	_ = handler.Log(AuditEvent{Action: ActionLoad})
	_ = handler.Log(AuditEvent{Action: ActionLoad})
	_ = handler.Log(AuditEvent{Action: ActionLoad})
	if got := handler.DroppedEvents(); got != 2 {
		t.Errorf("DroppedEvents() = %d, want 2", got)
	}
	if err := handler.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	// A send after close is also a lost event.
	_ = handler.Log(AuditEvent{Action: ActionLoad})
	if got := handler.DroppedEvents(); got != 3 {
		t.Errorf("DroppedEvents() after Close = %d, want 3", got)
	}
}

// TestAuditFailClosed_ChannelFull verifies the end-to-end path for the
// channel-drop case: a tiny buffer with no consumer, fail-closed on.
func TestAuditFailClosed_ChannelFull(t *testing.T) {
	// A one-slot buffered channel nobody drains: the load emits several
	// events, so at least one must be dropped.
	handler := NewCloseableChannelHandler(1)
	loader := newFailClosedLoader(t, true, func(c *Config) { c.AuditHandler = handler })
	defer func() { _ = loader.Close() }() // best-effort cleanup

	// The load emits several events into a one-slot buffer nobody drains;
	// at least one drop must latch and fail the load.
	loadErr := loader.LoadFiles("audit.env")
	if loadErr == nil {
		t.Fatal("LoadFiles() = nil, want ErrAuditFailed (events dropped on full channel)")
	}
	if !strings.Contains(loadErr.Error(), "audit") && !errors.Is(loadErr, ErrAuditFailed) {
		t.Fatalf("LoadFiles() error = %v, want an audit failure", loadErr)
	}
	if handler.DroppedEvents() == 0 {
		t.Error("DroppedEvents() = 0, want > 0")
	}
}

// TestAuditFailClosed_CustomAuditorWithoutTakeFailure pins
// auditCheckFailClosed's interface-assertion branch (env.go): a CustomAuditor
// that does NOT implement TakeFailure cannot participate in fail-closed
// signaling, so operations succeed silently — the documented contract
// (config.go: only a TakeFailure-implementing CustomAuditor is consulted).
func TestAuditFailClosed_CustomAuditorWithoutTakeFailure(t *testing.T) {
	loader := newFailClosedLoader(t, true, func(c *Config) {
		c.CustomAuditor = &mockAuditLogger{} // LogError only — no TakeFailure
	})
	defer func() { _ = loader.Close() }() // best-effort cleanup

	if err := loader.Set("SOME_KEY", "value"); err != nil {
		t.Errorf("Set() error = %v, want nil (CustomAuditor without TakeFailure is not consulted)", err)
	}
	if err := loader.LoadFiles("audit.env"); err != nil {
		t.Errorf("LoadFiles() error = %v, want nil (no fail-closed signal available)", err)
	}
}

// TestAuditFailClosed_HealthyPathNoFailure pins the TakeFailure()==nil tail
// (env.go): with fail-closed armed and a healthy built-in audit pipeline, a
// successful operation reports success — the check must not fabricate a
// failure when nothing was latched.
func TestAuditFailClosed_HealthyPathNoFailure(t *testing.T) {
	loader := newFailClosedLoader(t, true, func(c *Config) {
		c.AuditHandler = NewCloseableChannelHandler(64) // healthy, room to spare
	})
	defer func() { _ = loader.Close() }() // best-effort cleanup

	if err := loader.LoadFiles("audit.env"); err != nil {
		t.Fatalf("LoadFiles() error = %v, want nil (healthy pipeline, no latched failure)", err)
	}
	if err := loader.Set("SOME_KEY", "value"); err != nil {
		t.Fatalf("Set() error = %v, want nil (healthy pipeline, no latched failure)", err)
	}
}

// ============================================================================
// Panicking / nil stream readers and writers (YAMLDecoder / YAMLEncoder)
// ============================================================================

// panickingReader's Read always panics: pins the SEC-003 containment on the
// decoder's construction-time consume of a user-supplied io.Reader.
type panickingReader struct{}

func (panickingReader) Read([]byte) (int, error) { panic("reader boom") }

// panickingWriter's Write always panics: pins the SEC-003 containment on the
// encoder's user-supplied io.Writer.
type panickingWriter struct{}

func (panickingWriter) Write([]byte) (int, error) { panic("writer boom") }

// TestSEC003_YAMLDecoderNilReader pins NewYAMLDecoder's fail-closed reader
// checks: an untyped nil reader is rejected with a *ValidationError up front,
// and a typed-nil reader (not == nil, whose methods nil-deref) is caught by
// the read-path containment instead of crashing the process.
func TestSEC003_YAMLDecoderNilReader(t *testing.T) {
	_, err := NewYAMLDecoder(nil)
	if err == nil {
		t.Fatal("NewYAMLDecoder(nil) = nil error, want ValidationError")
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("NewYAMLDecoder(nil) error type = %T, want *ValidationError", err)
	}

	if _, err := NewYAMLDecoder((*bytes.Reader)(nil)); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("NewYAMLDecoder(typed-nil) err = %v, want contained panic error", err)
	}
}

// TestSEC003_YAMLDecoderPanickingReader pins the decoder's construction-read
// containment: a user reader whose Read panics surfaces as a creation error.
func TestSEC003_YAMLDecoderPanickingReader(t *testing.T) {
	if _, err := NewYAMLDecoder(panickingReader{}); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("NewYAMLDecoder(panickingReader{}) err = %v, want contained panic error", err)
	}
}

// TestSEC003_YAMLEncoderPanickingWriter pins the encoder's write containment:
// a user writer whose Write panics — including a typed-nil writer, which the
// w == nil guard in Encode cannot catch — surfaces as an error from Encode.
func TestSEC003_YAMLEncoderPanickingWriter(t *testing.T) {
	if err := NewYAMLEncoder(panickingWriter{}).Encode(map[string]string{"A": "1"}); err == nil ||
		!strings.Contains(err.Error(), "panicked") {
		t.Fatalf("Encode(panickingWriter) err = %v, want contained panic error", err)
	}
	if err := NewYAMLEncoder((*bytes.Buffer)(nil)).Encode(map[string]string{"A": "1"}); err == nil ||
		!strings.Contains(err.Error(), "panicked") {
		t.Fatalf("Encode(typed-nil writer) err = %v, want contained panic error", err)
	}
}
