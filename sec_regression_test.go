package env

// Regression tests for the SEC-001 security audit fixes (2026-09-06),
// root-package surface. Internal-package counterparts live in
// internal/sec_regression_test.go.

import (
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/cybergodev/env/internal"
)

// TestSEC01_UnmarshalMapJSONEnforcesForbiddenKeys pins the SEC-002 contract:
// the no-config JSON/YAML shortcut now runs the DefaultConfig validation
// pipeline, so the built-in forbidden-key policy applies uniformly.
func TestSEC01_UnmarshalMapJSONEnforcesForbiddenKeys(t *testing.T) {
	if _, err := UnmarshalMap(`{"PATH": "/evil"}`, FormatJSON); err == nil {
		t.Fatal("UnmarshalMap(JSON) accepted a forbidden key PATH")
	} else if !errors.Is(err, ErrForbiddenKey) {
		t.Fatalf("UnmarshalMap(JSON) error = %v, want it to match ErrForbiddenKey", err)
	}

	if _, err := UnmarshalMap("path: /evil\n", FormatYAML); err == nil {
		t.Fatal("UnmarshalMap(YAML) accepted a forbidden key PATH")
	} else if !errors.Is(err, ErrForbiddenKey) {
		t.Fatalf("UnmarshalMap(YAML) error = %v, want it to match ErrForbiddenKey", err)
	}
}

// TestSEC01_UnmarshalMapEnvStillRejectsForbiddenKeys pins that the .env path
// (which already validated) is unchanged after the JSON/YAML paths were
// brought to parity.
func TestSEC01_UnmarshalMapEnvStillRejectsForbiddenKeys(t *testing.T) {
	if _, err := UnmarshalMap("PATH=/evil\n"); err == nil {
		t.Fatal("UnmarshalMap(.env) accepted a forbidden key PATH")
	} else if !errors.Is(err, ErrForbiddenKey) {
		t.Fatalf("UnmarshalMap(.env) error = %v, want it to match ErrForbiddenKey", err)
	}
}

// TestSEC01_UnmarshalIntoDoesNotLeakValue pins the public contract: a
// conversion failure during struct mapping must not embed the raw value in
// the error message (values are frequently secrets).
func TestSEC01_UnmarshalIntoDoesNotLeakValue(t *testing.T) {
	const secret = "s3cr3t-PIN-9876"
	type Cfg struct {
		Pin int `env:"DB_PASSWORD"`
	}
	err := UnmarshalInto(map[string]string{"DB_PASSWORD": secret}, &Cfg{})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("raw value leaked: %v", err)
	}
	if !IsMarshalError(err) {
		t.Errorf("want MarshalError, got %T: %v", err, err)
	}
	var ve *ValidationError
	if errors.As(err, &ve) {
		t.Error("must not be a ValidationError carrying the value in .Value")
	}
}

// capturingAuditHandler records delivered events for assertions.
type capturingAuditHandler struct {
	events []AuditEvent
}

func (h *capturingAuditHandler) Log(e AuditEvent) error {
	h.events = append(h.events, e)
	return nil
}

func (h *capturingAuditHandler) Close() error { return nil }

// TestSEC01_TypedGetterParseFailureDoesNotLeakValue pins the getter-boundary
// invariant: a typed getter (GetInt, ...) failing to parse a value stored
// under a sensitive key must surface the raw value nowhere — the getter
// returns the default and discards the parse error (whose ValidationError
// carries only content-masked text), and the audit Reason renders the error
// text, which excludes .Value. This pin fails loudly if a future change
// starts returning or logging the value; key-aware masking stays unnecessary
// at this boundary.
func TestSEC01_TypedGetterParseFailureDoesNotLeakValue(t *testing.T) {
	const secret = "hunter2-supersecret"
	handler := &capturingAuditHandler{}

	cfg := DefaultConfig()
	cfg.Filenames = nil
	cfg.ComponentConfig.AuditEnabled = true
	cfg.ComponentConfig.AuditHandler = handler
	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = loader.Close() }()

	if err := loader.Set("DB_PASSWORD", secret); err != nil {
		t.Fatalf("Set() error = %v", err)
	}

	if got := loader.GetInt("DB_PASSWORD", 42); got != 42 {
		t.Errorf("GetInt = %d, want the default 42", got)
	}
	if got := GetSliceFrom[int](loader, "DB_PASSWORD"); got != nil {
		t.Errorf("GetSliceFrom[int] = %v, want nil (elements fail to parse)", got)
	}

	for _, e := range handler.events {
		if strings.Contains(e.Reason, secret) {
			t.Errorf("audit event (action=%s key=%q) leaked the raw value: %q",
				e.Action, e.Key, e.Reason)
		}
	}
}

// TestSEC02_UnmarshalMapYAMLTokenCap exercises the YAML token cap through
// the public UnmarshalMap path. The line count is derived from
// internal.HardMaxYAMLTokens so the pin cannot silently detach from the
// constant ("a\n" yields 2 tokens per line; HardMaxYAMLTokens/2+1 lines cross
// the cap).
func TestSEC02_UnmarshalMapYAMLTokenCap(t *testing.T) {
	input := strings.Repeat("a\n", internal.HardMaxYAMLTokens/2+1)
	_, err := UnmarshalMap(input, FormatYAML)
	if err == nil {
		t.Fatal("expected token cap error")
	}
	if !strings.Contains(err.Error(), "token count") {
		t.Errorf("error should mention token count: %v", err)
	}
}

// (TestSEC04_MaskSensitiveInStringMasksPatterns was removed in the FIX-001
// pass: its single assertion is the "masks secret pair" row of
// TestSensitiveHelpersWiring in secure_test.go, which also pins the
// truncation boundary; the authoritative pattern matrix lives in internal
// as TestSEC04_MaskInStringSanitizesPatterns.)

// TestSEC03_ExpansionFileOnly verifies the ExpansionFileOnly scope:
// file-local references expand normally, while references that would fall
// back to the process environment expand to empty. This is now the default
// scope, exercised explicitly here to pin the mechanism.
func TestSEC03_ExpansionFileOnly(t *testing.T) {
	t.Setenv("SECRET_PROCESS_TOKEN", "topsecret-xyz") // auto-restored after the test

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }() // best-effort restore

	content := "FOO=file-local\nLOCAL_REF=${FOO}\nLEAK=${SECRET_PROCESS_TOKEN}\n"
	if err := os.WriteFile(".env.sec03", []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Filenames = []string{".env.sec03"}
	cfg.ExpansionScope = ExpansionFileOnly
	loader, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loader.Close() }() // best-effort cleanup

	if v, _ := loader.Lookup("LOCAL_REF"); v != "file-local" {
		t.Errorf("LOCAL_REF = %q, want %q: file-local expansion must keep working", v, "file-local")
	}
	if v, _ := loader.Lookup("LEAK"); v != "" {
		t.Errorf("LEAK = %q, want empty: file-only scope must not read the process environment", v)
	}
}

// TestSEC03_DefaultIsFileOnly pins the SEC-003 default: a Loader built from
// DefaultConfig() must NOT read the process environment during expansion.
// The legacy dotenv fallback is now opt-in via ExpansionFileThenProcess.
func TestSEC03_DefaultIsFileOnly(t *testing.T) {
	t.Setenv("SEC03_PROCESS_VAR", "from-process")

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }() // best-effort restore

	if err := os.WriteFile(".env.sec03", []byte("REF=${SEC03_PROCESS_VAR}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Filenames = []string{".env.sec03"}
	loader, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loader.Close() }() // best-effort cleanup

	if v, _ := loader.Lookup("REF"); v != "" {
		t.Errorf("REF = %q, want empty (default scope must be file-only; process fallback is opt-in)", v)
	}
}

// TestSEC03_FileThenProcessOptIn verifies the legacy process-fallback scope
// still works when explicitly requested, so trusted-file callers can opt back
// into dotenv semantics after the SEC-003 default flip.
func TestSEC03_FileThenProcessOptIn(t *testing.T) {
	t.Setenv("SEC03_PROCESS_VAR", "from-process")

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }() // best-effort restore

	if err := os.WriteFile(".env.sec03", []byte("REF=${SEC03_PROCESS_VAR}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.Filenames = []string{".env.sec03"}
	cfg.ExpansionScope = ExpansionFileThenProcess
	loader, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loader.Close() }() // best-effort cleanup

	if v, _ := loader.Lookup("REF"); v != "from-process" {
		t.Errorf("REF = %q, want %q (FileThenProcess opt-in must keep dotenv semantics)", v, "from-process")
	}
}

// TestSEC06_KeyPatternRejectsInjectionEnablers verifies custom key patterns
// that accept separator/newline characters fail Config validation — such
// keys previously enabled .env round-trip injection via Marshal.
func TestSEC06_KeyPatternRejectsInjectionEnablers(t *testing.T) {
	for _, pattern := range []*regexp.Regexp{
		regexp.MustCompile(`^[A-Za-z](?s:.)*$`), // allows newline, '=', ':'
		regexp.MustCompile(`^[\w=]+$`),          // allows '='
		regexp.MustCompile(`^[\w:]+$`),          // allows ':'
	} {
		cfg := DefaultConfig()
		cfg.KeyPattern = pattern
		if err := cfg.Validate(); err == nil {
			t.Errorf("pattern %q should be rejected", pattern)
		}
	}

	// A safe custom pattern is still accepted.
	cfg := DefaultConfig()
	cfg.KeyPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)
	if err := cfg.Validate(); err != nil {
		t.Errorf("safe pattern rejected: %v", err)
	}
}

// TestSEC06_MarshalRejectsInjectionKeys keeps one representative example of
// Marshal refusing to emit a key that would re-parse as different lines (the
// injection primitive); internal SEC06 holds the full 17-case matrix across
// formats.
func TestSEC06_MarshalRejectsInjectionKeys(t *testing.T) {
	if _, err := Marshal(map[string]string{"A\nB=INJECTED": "1"}); err == nil {
		t.Error("Marshal(.env) accepted a key with an embedded newline")
	}
}

// TestSEC06_MarshalOutputIsLoadable pins the writer/reader agreement the
// dotted-key audit exposed: the store legitimately holds keys outside the
// .env grammar (Loader.Set accepts the IsValidJSONKey space, and YAML/JSON
// loads store literal dotted keys like "APNEWS.COM"), but Marshal used to
// emit them into a file this same library then refused to load —
// Marshal → UnmarshalMap failed on the library's own output. Keys that cannot
// round-trip must fail the marshal instead.
func TestSEC06_MarshalOutputIsLoadable(t *testing.T) {
	cookie := `Code=abc; g_state={"i_l":0}`

	// Keys the .env reader rejects: rejected at marshal time.
	for _, key := range []string{"apnews.com", "api-key", "user@host"} {
		if _, err := Marshal(map[string]string{key: cookie}, FormatEnv); err == nil {
			t.Errorf("Marshal(.env) accepted key %q, which the .env loader rejects on reload", key)
		}
	}
	// Keys the YAML reader rejects: rejected at marshal time.
	for _, key := range []string{"a#b", "a b", "a+b"} {
		if _, err := Marshal(map[string]string{key: cookie}, FormatYAML); err == nil {
			t.Errorf("Marshal(YAML) accepted key %q, which the YAML loader rejects on reload", key)
		}
	}

	// Every emitted document must reload to the same entries.
	loadable := []struct {
		format FileFormat
		key    string
	}{
		{FormatEnv, "APNEWS_COM"},
		{FormatYAML, "apnews.com"},
		{FormatJSON, "apnews.com"},
	}
	for _, tc := range loadable {
		out, err := Marshal(map[string]string{tc.key: cookie}, tc.format)
		if err != nil {
			t.Fatalf("Marshal(%v, key=%q) error = %v", tc.format, tc.key, err)
		}
		back, err := UnmarshalMap(out, tc.format)
		if err != nil {
			t.Fatalf("UnmarshalMap(Marshal(%v, key=%q)) error = %v (output: %q)", tc.format, tc.key, err, out)
		}
		if got := back[strings.ToUpper(tc.key)]; got != cookie {
			t.Errorf("%v round trip = %q, want %q", tc.format, got, cookie)
		}
	}
}

// TestSEC03_FileOnlyScopeNotTreatedAsZeroConfig pins the IsZero fix: a Config
// whose only non-default field is ExpansionScope used to be detected as a
// zero-value Config and silently replaced by DefaultConfig() inside New(),
// dropping the file-only expansion restriction without any error.
func TestSEC03_FileOnlyScopeNotTreatedAsZeroConfig(t *testing.T) {
	cfg := Config{ParsingConfig: ParsingConfig{ExpansionScope: ExpansionFileOnly}}
	if cfg.IsZero() {
		t.Fatal("Config with only ExpansionScope set must not be detected as zero — " +
			"New() would silently replace it with DefaultConfig() and drop the SEC-03 restriction")
	}

	// A partially-initialized Config now fails validation loudly, like any
	// other partially-filled Config, instead of being swapped for the default.
	if _, err := New(cfg); err == nil {
		t.Fatal("expected validation error for partially-initialized config, got nil")
	}
}

// TestSEC003_ZeroValueLoaderNoPanic pins the panic-safety contract for the
// zero-value Loader: every public method fails closed (ErrClosed from
// state-changing methods, zero values from getters) instead of
// dereferencing the nil internal map/factory. Valid Loaders from New() are
// unaffected — vars is always non-nil there.
func TestSEC003_ZeroValueLoaderNoPanic(t *testing.T) {
	var l Loader

	if !l.IsClosed() {
		t.Error("zero-value Loader should report IsClosed()=true (unusable)")
	}
	assertUnusableLoader(t, &l, "zero-value Loader")
	if err := l.Close(); err != nil {
		t.Errorf("Close on zero-value Loader: err = %v, want nil", err)
	}
	if got := GetSliceFrom[string](&l, "K"); got != nil {
		t.Errorf("GetSliceFrom on zero-value Loader = %v, want nil", got)
	}
}

// TestSEC003_ParserFactoryPanicReturnsError pins the construction boundary:
// a user-supplied ParserFactory that panics surfaces as a creation error
// from createParsers (and therefore New/LoadWithConfig) instead of crashing
// the process — the same containment the auditor applies to user handlers.
func TestSEC003_ParserFactoryPanicReturnsError(t *testing.T) {
	format := nextTestFormat()

	globalParserRegistry.mu.Lock()
	globalParserRegistry.factories[format] = func(cfg Config, factory *ComponentFactory) (EnvParser, error) {
		panic("simulated factory panic")
	}
	globalParserRegistry.hasCustom.Store(true)
	globalParserRegistry.mu.Unlock()

	defer func() {
		globalParserRegistry.mu.Lock()
		delete(globalParserRegistry.factories, format)
		globalParserRegistry.mu.Unlock()
	}()

	cfg := DefaultConfig()
	factory := cfg.buildComponentFactory()
	defer func() { _ = factory.Close() }() // best-effort cleanup

	parsers, err := createParsers(cfg, factory)
	if err == nil {
		for _, p := range parsers {
			if closer, ok := p.(io.Closer); ok {
				_ = closer.Close()
			}
		}
		t.Fatal("createParsers should return an error for a panicking factory")
	}
	if !strings.Contains(err.Error(), "panicked") {
		t.Errorf("error should mention the panic: %v", err)
	}
}
