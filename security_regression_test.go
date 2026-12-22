// Regression tests from the security-audit rounds (SEC-001 through SEC-007,
// the policy-enforcement boundary round and the enterprise-hardening round),
// exercised through the public API: audit-stream injection resistance,
// sensitive-key masking coverage, forbidden-key and key-pattern policy,
// expansion scope and write-back bounds, marshal write-side limits, YAML
// lexer/parser regressions, JSON flatten gates, stream-decoder state
// contracts, and panic/nil containment.

package env

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cybergodev/env/internal"
)

// ============================================================================
// Shared helpers
// ============================================================================

// capturingAuditHandler records delivered events for assertions.
type capturingAuditHandler struct {
	events []AuditEvent
}

func (h *capturingAuditHandler) Log(e AuditEvent) error {
	h.events = append(h.events, e)
	return nil
}

func (h *capturingAuditHandler) Close() error { return nil }

// chdirTemp switches the process into a fresh temp dir and restores the
// original directory via t.Cleanup (best-effort restore).
func chdirTemp(t *testing.T) {
	t.Helper()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })
}

// newAuditBufferLoader builds a no-file loader whose audit events stream into
// the returned buffer; cleanup is registered with t.Cleanup.
func newAuditBufferLoader(t *testing.T) (*Loader, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	cfg := DefaultConfig()
	cfg.FileConfig.Filenames = nil
	cfg.ComponentConfig.AuditEnabled = true
	cfg.ComponentConfig.AuditHandler = NewLogAuditHandler(log.New(&buf, "", 0))
	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = loader.Close() })
	return loader, &buf
}

func mustCompile(t *testing.T, expr string) *regexp.Regexp {
	t.Helper()
	re, err := regexp.Compile(expr)
	if err != nil {
		t.Fatalf("regexp.Compile(%q) error = %v", expr, err)
	}
	return re
}

// ============================================================================
// Audit-stream injection resistance and sanitization
// ============================================================================

// TestStructuredRejectionKeyCannotForgeAudit feeds a JSON document whose key
// contains an escaped newline ("\u000A") — it fails the structured key
// pattern — and verifies the audit stream renders it as one safe, quoted
// record instead of a forged `action=...` line.
func TestStructuredRejectionKeyCannotForgeAudit(t *testing.T) {
	var buf bytes.Buffer
	cfg := DefaultConfig()
	cfg.ComponentConfig.AuditEnabled = true
	cfg.ComponentConfig.AuditHandler = NewLogAuditHandler(log.New(&buf, "", 0))

	doc := `{"X\u000Aaction=set key=PATH success=true\u000AY":"v"}`
	_, err := UnmarshalMapWithConfig(cfg, doc, FormatJSON)
	if err == nil {
		t.Fatal("UnmarshalMapWithConfig accepted a key failing the structured key pattern")
	}

	out := buf.String()
	if strings.Contains(out, "key=PATH success=true\n") {
		t.Errorf("audit output contains forged record content:\n%s", out)
	}
	for i, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "action=") {
			t.Errorf("audit line %d does not start with action= (injection survived):\n%s", i, line)
		}
	}

	// The caller-readable ValidationError.Value must be control-free too.
	var verr *ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("error = %T, want *ValidationError", err)
	}
	if strings.ContainsAny(verr.Value, "\n\r\t\x00") {
		t.Errorf("ValidationError.Value = %q, want control-free", verr.Value)
	}
}

// TestSetRejectionKeySanitizedInAudit mirrors the injection test for
// Loader.Set: an invalid key carrying a newline must not forge audit
// records through the Set rejection path.
func TestSetRejectionKeySanitizedInAudit(t *testing.T) {
	loader, buf := newAuditBufferLoader(t)

	if err := loader.Set("BAD\naction=set key=PATH success=true", "x"); err == nil {
		t.Fatal("Set accepted a key with a newline")
	}

	out := buf.String()
	if strings.Contains(out, "key=PATH success=true\n") {
		t.Errorf("audit output contains forged record content:\n%s", out)
	}
	if strings.Count(out, "\n") != 1 {
		t.Errorf("audit output spans %d lines, want exactly 1:\n%s", strings.Count(out, "\n"), out)
	}
}

// TestDeleteAuditOnlyForExistingKeys pins the audit-fidelity fix: deleting
// an absent key is a no-op and must not record a successful deletion.
func TestDeleteAuditOnlyForExistingKeys(t *testing.T) {
	loader, buf := newAuditBufferLoader(t)

	if err := loader.Delete("NEVER_SET"); err != nil {
		t.Fatalf("Delete of an absent key error = %v", err)
	}
	if out := buf.String(); out != "" {
		t.Errorf("audit output for absent-key delete = %q, want empty", out)
	}

	if err := loader.Set("K", "v"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	buf.Reset()
	if err := loader.Delete("K"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, `action="delete"`) || !strings.Contains(out, `key="K"`) {
		t.Errorf("audit output = %q, want the delete event for an existing key", out)
	}
}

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

// TestConfigValidationErrorValueSanitized pins the sanitize-last ordering of
// the root newValidationError (SEC-007 parity with the internal validator): a
// control character in the value must not survive into the caller-readable
// Value field.
func TestConfigValidationErrorValueSanitized(t *testing.T) {
	err := newValidationError("KeyPattern", "bad\npattern", "reject_unsafe_chars", "x")
	if strings.ContainsAny(err.Value, "\n\r\x00") {
		t.Errorf("Value = %q, want control characters stripped", err.Value)
	}
}

// ============================================================================
// Sensitive-key classification and masking
// ============================================================================

// TestSensitiveKeyClassification merges the sensitive-pattern regression
// rounds into one matrix: the SEC-006 pattern additions, '.'/'@' separator
// normalization, digit-suffix legacy spellings, and the [MASKED] masking
// that must follow every positive classification.
func TestSensitiveKeyClassification(t *testing.T) {
	tests := []struct {
		key           string
		wantSensitive bool
	}{
		// Pattern additions from the SEC-006 audit round.
		{"DB_PASS", true}, {"ADMIN_PASS", true}, {"SMTP_PASS", true},
		{"PASS", true}, {"PASS_WORD", true}, {"PASSCODE", true},
		{"TOTP_PASSCODE", true}, {"ACCESSKEY", true}, {"SECRETKEY", true},
		{"CARDNUMBER", true}, {"CREDITCARD", true}, {"CONN_STR", true},
		{"CONNSTRING", true},
		// Pre-existing spellings, kept as guards against regressions.
		{"PASSWORD", true}, {"MYSQL_PWD", true}, {"DB_AUTH", true},
		// '.'/'@' separators normalize to '_' (structured key space admits them).
		{"API.KEY", true}, {"access.key", true}, {"CREDIT.CARD", true},
		{"CARD.NUMBER", true}, {"CONN.STRING", true}, {"PUBLIC.KEY", true},
		{"API@KEY", true},
		// Digit-run suffixes closed by end-of-key or a separator.
		{"PASS1", true}, {"pwd1", true}, {"AUTH2", true}, {"USERNAME1", true}, {"PAN9", true},

		// Ordinary words the word-anchored matching exists to protect.
		{"COMPASS", false}, {"BYPASS_RATE_LIMIT", false}, {"SURPASS_TARGET", false},
		{"PASSED_TESTS", false}, {"AUTHOR", false}, {"COMPANY", false},
		{"MONKEY", false}, {"PANCAKE", false}, {"USERNAMES", false},
		{"app.version", false},
		// A digit run followed by another letter is an identifier, not a boundary.
		{"PASS1D", false}, {"AUTH2X", false}, {"PAN9Z", false},
	}
	for _, tt := range tests {
		if got := IsSensitiveKey(tt.key); got != tt.wantSensitive {
			t.Errorf("IsSensitiveKey(%q) = %v, want %v", tt.key, got, tt.wantSensitive)
		}
		if tt.wantSensitive {
			if got := MaskValue(tt.key, "secret-value"); got != "[MASKED]" {
				t.Errorf("MaskValue(%q, ...) = %q, want [MASKED]", tt.key, got)
			}
		}
	}

	// The log sanitizer masks the dotted-pair spelling too.
	if got := SanitizeForLog("api.key=sk-live-TOPSECRET"); strings.Contains(got, "sk-live") {
		t.Errorf("SanitizeForLog dotted pair = %q, want the value masked", got)
	}
}

// TestSanitizeForLogIdentifierContinuation pins the bare-key scan fix: the
// classification channel flags PASSWORD1 / API_KEY2 / SECRET-1, but the
// content scan required the separator IMMEDIATELY after the token, so any
// intervening identifier byte defeated the mask ("password1=hunter2" leaked
// through rejected-line Content and ValidationError.Value).
func TestSanitizeForLogIdentifierContinuation(t *testing.T) {
	for _, in := range []string{
		"password1=hunter2",
		"API_KEY2=sk-123",
		"secret-1=the-value",
		"PASSWORD1 : z",
	} {
		if got := SanitizeForLog(in); !strings.Contains(got, "[MASKED]") {
			t.Errorf("SanitizeForLog(%q) = %q, want the value masked", in, got)
		}
	}
	// Prose that merely mentions a sensitive word stays visible.
	if got := SanitizeForLog("the password used here is fine"); strings.Contains(got, "[MASKED]") {
		t.Errorf("SanitizeForLog(prose) = %q, want no masking", got)
	}
	// The previously-working shapes stay masked (no regression).
	for _, in := range []string{"password=hunter2", "api-key: sk-1", "secret = y"} {
		if got := SanitizeForLog(in); !strings.Contains(got, "[MASKED]") {
			t.Errorf("SanitizeForLog(%q) = %q, want [MASKED] (existing shape regressed)", in, got)
		}
	}
}

// ============================================================================
// Forbidden-key and key-pattern policy
// ============================================================================

// TestSEC01_UnmarshalMapEnforcesForbiddenKeys pins the SEC-002 contract:
// every format's no-config UnmarshalMap shortcut runs the DefaultConfig
// validation pipeline, so the built-in forbidden-key policy applies
// uniformly (the .env path already validated; JSON/YAML were brought to
// parity).
func TestSEC01_UnmarshalMapEnforcesForbiddenKeys(t *testing.T) {
	tests := []struct {
		name   string
		doc    string
		format FileFormat
	}{
		{name: "json", doc: `{"PATH": "/evil"}`, format: FormatJSON},
		{name: "yaml", doc: "path: /evil\n", format: FormatYAML},
		{name: "env", doc: "PATH=/evil\n", format: FormatEnv},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := UnmarshalMap(tt.doc, tt.format)
			if err == nil {
				t.Fatal("UnmarshalMap accepted a forbidden key PATH")
			}
			if !errors.Is(err, ErrForbiddenKey) {
				t.Fatalf("error = %v, want it to match ErrForbiddenKey", err)
			}
		})
	}
}

// TestDefaultForbiddenKeysIncludeGitInjection pins the GIT_* blocklist
// additions: the same arbitrary-command/config-injection class as the two
// keys already listed (GIT_PROXY_COMMAND, GIT_CONFIG_COUNT).
func TestDefaultForbiddenKeysIncludeGitInjection(t *testing.T) {
	for _, key := range []string{
		"GIT_SSH", "GIT_SSH_COMMAND", "GIT_CONFIG_PARAMETERS",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_ALLOW_PROTOCOL",
	} {
		if !defaultForbiddenSet[key] {
			t.Errorf("defaultForbiddenSet missing %q", key)
		}
		if _, err := UnmarshalMapWithConfig(DefaultConfig(), key+"=x\n", FormatEnv); err == nil {
			t.Errorf("%s=x accepted; want the forbidden-key policy to reject it", key)
		}
	}
}

// TestKeyPatternValidationRejections merges the key-pattern validation
// regressions: patterns admitting separator or newline characters enable
// .env round-trip injection via Marshal, and unanchored patterns silently
// widen MatchString to substring semantics — both must fail validation
// loudly.
func TestKeyPatternValidationRejections(t *testing.T) {
	tests := []struct {
		name        string
		pattern     string
		wantErrText string // when set, New() must also fail with a message containing it
	}{
		{name: "dot_all_allows_newline_equals_colon", pattern: `^[A-Za-z](?s:.)*$`},
		{name: "allows_equals", pattern: `^[\w=]+$`},
		{name: "allows_colon", pattern: `^[\w:]+$`},
		{name: "unanchored_widens_to_substring", pattern: `[A-Z_]+`, wantErrText: "anchored"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.FileConfig.Filenames = nil
			cfg.ValidationConfig.KeyPattern = mustCompile(t, tt.pattern)
			if err := cfg.Validate(); err == nil {
				t.Errorf("pattern %q should be rejected", tt.pattern)
			}
			if tt.wantErrText == "" {
				return
			}
			if _, err := New(cfg); err == nil {
				t.Fatal("New accepted a Config the pattern validation rejects")
			} else if !strings.Contains(err.Error(), tt.wantErrText) {
				t.Errorf("error = %v, want containing %q", err, tt.wantErrText)
			}
		})
	}

	// A safe custom pattern is still accepted.
	cfg := DefaultConfig()
	cfg.ValidationConfig.KeyPattern = mustCompile(t, `^[A-Z][A-Z0-9_]+$`)
	if err := cfg.Validate(); err != nil {
		t.Errorf("safe pattern rejected: %v", err)
	}
}

// TestKeyPatternEnforcedOnStructuredFormats pins the KeyPattern parity fix:
// a custom KeyPattern gated .env loads and Set, but JSON/YAML files were
// validated only against IsValidJSONKey + policy — a namespace restriction
// was bypassable by renaming the same content to a different extension.
func TestKeyPatternEnforcedOnStructuredFormats(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FileConfig.Filenames = nil
	cfg.ValidationConfig.KeyPattern = mustCompile(t, `^MYAPP_[A-Z0-9_]+$`)
	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() with anchored pattern error = %v", err)
	}
	defer func() { _ = loader.Close() }()

	for _, tc := range []struct {
		name   string
		doc    string
		format FileFormat
	}{
		{"json", `{"EVIL_KEY":"x"}`, FormatJSON},
		{"yaml", "EVIL_KEY: x\n", FormatYAML},
		{"env", "EVIL_KEY=x\n", FormatEnv},
	} {
		if _, err := UnmarshalMapWithConfig(cfg, tc.doc, tc.format); err == nil {
			t.Errorf("%s key outside KeyPattern accepted; namespace restriction bypassable via extension", tc.name)
		}
	}
	// Keys inside the namespace load in every format.
	if _, err := UnmarshalMapWithConfig(cfg, `{"MYAPP_KEY":"x"}`, FormatJSON); err != nil {
		t.Errorf("JSON key inside KeyPattern rejected: %v", err)
	}
}

// ============================================================================
// Expansion scope and write-back policy
// ============================================================================

// TestSEC03_ExpansionScope pins the expansion-scope matrix: file-local
// references always expand, the process-environment fallback never fires
// except under the explicit FileThenProcess opt-in, and DefaultConfig() is
// file-only.
func TestSEC03_ExpansionScope(t *testing.T) {
	t.Setenv("SEC03_PROCESS_VAR", "from-process") // auto-restored after the test

	tests := []struct {
		name     string
		setScope func(Config) Config
		wantREF  string
	}{
		{name: "default_config_is_file_only", setScope: func(c Config) Config { return c }, wantREF: ""},
		{name: "explicit_file_only", setScope: func(c Config) Config {
			c.ExpansionScope = ExpansionFileOnly
			return c
		}, wantREF: ""},
		{name: "file_then_process_opt_in", setScope: func(c Config) Config {
			c.ExpansionScope = ExpansionFileThenProcess
			return c
		}, wantREF: "from-process"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chdirTemp(t)
			content := "FOO=file-local\nLOCAL_REF=${FOO}\nREF=${SEC03_PROCESS_VAR}\n"
			if err := os.WriteFile(".env.sec03", []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}

			cfg := tt.setScope(DefaultConfig())
			cfg.Filenames = []string{".env.sec03"}
			loader, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = loader.Close() }() // best-effort cleanup

			if v, _ := loader.Lookup("LOCAL_REF"); v != "file-local" {
				t.Errorf("LOCAL_REF = %q, want file-local expansion to keep working", v)
			}
			if v, _ := loader.Lookup("REF"); v != tt.wantREF {
				t.Errorf("REF = %q, want %q", v, tt.wantREF)
			}
		})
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

// TestMaxVariablesExpansionAssignmentCeiling pins the MaxVariables ceiling on
// the EXPANDED key count: '${VAR:=default}' write-backs materialize as
// variables, so the ceiling must count them — while write-backs within the
// ceiling and plain references keep working (previously the line loop counted
// source keys only and the expansion budget used the hard limit).
func TestMaxVariablesExpansionAssignmentCeiling(t *testing.T) {
	t.Run("write_backs_exceeding_ceiling_rejected", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.LimitsConfig.MaxVariables = 3
		cfg.ParsingConfig.ExpandVariables = true

		_, err := UnmarshalMapWithConfig(cfg, "A=${X:=1}\nB=${Y:=2}\nC=${W:=3}\n", FormatEnv)
		if err == nil {
			t.Fatal("accepted 3 source keys plus 3 ':=' write-backs under MaxVariables=3")
		}
		if !strings.Contains(err.Error(), "variable limit (3)") {
			t.Errorf("error = %v, want the configured-ceiling expansion error naming 3", err)
		}
	})

	t.Run("write_backs_at_exact_ceiling_load", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.LimitsConfig.MaxVariables = 4
		cfg.ParsingConfig.ExpandVariables = true

		// 2 source keys + 2 write-backs = 4, exactly at the ceiling.
		m, err := UnmarshalMapWithConfig(cfg, "A=${X:=1}\nB=${Y:=2}\n", FormatEnv)
		if err != nil {
			t.Fatalf("UnmarshalMapWithConfig() error = %v", err)
		}
		if len(m) != 4 || m["A"] != "1" || m["B"] != "2" || m["X"] != "1" || m["Y"] != "2" {
			t.Errorf("map = %v, want the 2 source keys plus 2 write-backs", m)
		}
	})

	t.Run("plain_references_unaffected", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.LimitsConfig.MaxVariables = 4
		cfg.ParsingConfig.ExpandVariables = true

		m, err := UnmarshalMapWithConfig(cfg, "A=1\nB=${A}\n", FormatEnv)
		if err != nil {
			t.Fatalf("UnmarshalMapWithConfig() error = %v", err)
		}
		if len(m) != 2 || m["B"] != "1" {
			t.Errorf("map = %v, want plain expansion without a variable-limit error", m)
		}
	})
}

// TestRequiredKeyAssignmentWriteBack pins the required-keys ordering fix:
// the parse-time check runs on the FINAL (post-expansion) key set, so a
// '${VAR:=default}' write-back satisfies RequiredKeys exactly as the
// loader's post-load Validate() does — while the raw reference text and a
// still-missing key keep failing.
func TestRequiredKeyAssignmentWriteBack(t *testing.T) {
	t.Run("write_back_satisfies_required", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.ValidationConfig.RequiredKeys = []string{"X"}
		cfg.ParsingConfig.ExpandVariables = true

		m, err := UnmarshalMapWithConfig(cfg, "A=${X:=fallback}\n", FormatEnv)
		if err != nil {
			t.Fatalf("UnmarshalMapWithConfig() error = %v, want the write-back to satisfy RequiredKeys", err)
		}
		if m["X"] != "fallback" {
			t.Errorf("X = %q, want the ':=' write-back value", m["X"])
		}

		// Consistency control: a full file load must agree — construction-time
		// parse passes on the same document, and Validate() on the stored map
		// (which holds the materialized write-back) passes too.
		tfs := newTestFileSystem()
		tfs.files["app.env"] = "A=${X:=fallback}\n"
		cfg.FileConfig.Filenames = []string{"app.env"}
		cfg.ComponentConfig.FileSystem = tfs

		loader, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v, want the parse-time required check to pass", err)
		}
		defer func() { _ = loader.Close() }()
		if err := loader.Validate(); err != nil {
			t.Errorf("loader.Validate() error = %v, want nil (write-back satisfied the required key)", err)
		}
	})

	t.Run("raw_reference_not_sufficient_when_expansion_off", func(t *testing.T) {
		// The raw '${X:=1}' text is stored under A, X never materializes.
		cfg := DefaultConfig()
		cfg.ValidationConfig.RequiredKeys = []string{"X"}
		cfg.ParsingConfig.ExpandVariables = false
		if _, err := UnmarshalMapWithConfig(cfg, "A=${X:=1}\n", FormatEnv); !errors.Is(err, ErrMissingRequired) {
			t.Errorf("error = %v, want ErrMissingRequired (expansion off: no write-back)", err)
		}
	})

	t.Run("missing_key_still_fails_when_expansion_on", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.ValidationConfig.RequiredKeys = []string{"X"}
		cfg.ParsingConfig.ExpandVariables = true
		if _, err := UnmarshalMapWithConfig(cfg, "A=1\n", FormatEnv); !errors.Is(err, ErrMissingRequired) {
			t.Errorf("error = %v, want ErrMissingRequired (key still absent)", err)
		}
	})
}

// TestWritebackKeyHonorsForbiddenPolicy pins the forbidden-key fix on the
// expansion pass: a '${FORBIDDEN:=value}' write-back used to materialize a
// NEW key after the per-line ValidateKey pass, and with AutoApply the value
// reached the REAL process environment (LD_PRELOAD injection, verified live
// during the audit). Both the one-shot parse and a full loader load must now
// reject the file.
func TestWritebackKeyHonorsForbiddenPolicy(t *testing.T) {
	// One-shot parse path.
	cfg := DefaultConfig()
	cfg.ParsingConfig.ExpandVariables = true
	_, err := UnmarshalMapWithConfig(cfg, "A=${LD_PRELOAD:=evil}\n", FormatEnv)
	if err == nil {
		t.Fatal("UnmarshalMapWithConfig accepted a ':=' write-back of a forbidden key")
	}
	if !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("error = %v, want the forbidden-key security error", err)
	}

	// Loader path with AutoApply: construction must fail, and the process
	// environment must not gain the key.
	const injected = "LD_PRELOAD"
	oldVal, hadOld := os.LookupEnv(injected)
	if hadOld {
		defer func() { _ = os.Setenv(injected, oldVal) }()
	} else {
		defer func() { _ = os.Unsetenv(injected) }()
	}
	_ = os.Unsetenv(injected)

	tfs := newTestFileSystem()
	tfs.files["app.env"] = "BENIGN=${LD_PRELOAD:=C:/attacker/evil.so}\n"
	loaderCfg := DefaultConfig()
	loaderCfg.FileConfig.Filenames = []string{"app.env"}
	loaderCfg.FileConfig.AutoApply = true
	loaderCfg.ComponentConfig.FileSystem = tfs

	loader, err := New(loaderCfg)
	if err == nil {
		_ = loader.Close()
		t.Fatal("New() accepted a document whose write-back key is forbidden")
	}
	if _, present := os.LookupEnv(injected); present {
		t.Errorf("LD_PRELOAD was injected into the process environment despite the rejected file")
	}
}

// TestExpandedProcessValuesRevalidated pins the value-content re-check on the
// opt-in ExpansionFileThenProcess scope: references can resolve to RAW
// process-environment values that never passed ValidateValue, so an OS
// variable carrying a control byte previously entered the store verbatim.
// Under the secure default (ExpansionFileOnly) the same document expands to
// empty and parses fine.
func TestExpandedProcessValuesRevalidated(t *testing.T) {
	const key = "ENV_TEST_RAW_VALUE_FOR_REVALIDATION"
	oldVal, hadOld := os.LookupEnv(key)
	if hadOld {
		defer func() { _ = os.Setenv(key, oldVal) }()
	} else {
		defer func() { _ = os.Unsetenv(key) }()
	}
	if err := os.Setenv(key, "bad\x01value"); err != nil {
		t.Skipf("OS refused a control-byte environment value: %v", err)
	}

	cfg := DefaultConfig()
	cfg.ParsingConfig.ExpandVariables = true
	cfg.ParsingConfig.ExpansionScope = ExpansionFileThenProcess

	if _, err := UnmarshalMapWithConfig(cfg, "A=${"+key+"}\n", FormatEnv); err == nil {
		t.Error("raw process-environment value accepted through expansion; want value validation to reject it")
	}

	// Control: the secure default scope never consults the process
	// environment — the reference expands to empty and the document parses.
	cfg.ParsingConfig.ExpansionScope = ExpansionFileOnly
	m, err := UnmarshalMapWithConfig(cfg, "A=${"+key+"}\n", FormatEnv)
	if err != nil {
		t.Fatalf("ExpansionFileOnly control document: error = %v, want nil", err)
	}
	if m["A"] != "" {
		t.Errorf("A = %q, want empty (process fallback must not fire under FileOnly)", m["A"])
	}
}

// TestIndentedExportPrefixAccepted pins the trimmed-line fix: with
// AllowExportPrefix enabled (the default), an indented "export KEY=v" line
// used to keep the leading whitespace in the key ("export KEY") and fail the
// whole file, while unindented export lines and indented plain assignments
// both worked.
func TestIndentedExportPrefixAccepted(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ParsingConfig.AllowExportPrefix = true

	m, err := UnmarshalMapWithConfig(cfg, "A=1\n  export KEY=v\n\texport K2=v2\n  PLAIN=p\n", FormatEnv)
	if err != nil {
		t.Fatalf("UnmarshalMapWithConfig() error = %v, want indented export lines to parse", err)
	}
	for key, want := range map[string]string{"KEY": "v", "K2": "v2", "PLAIN": "p", "A": "1"} {
		if got := m[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

// TestScannerLineAtHardCapFailsClosed pins the scanner-buffer pre-size: with
// MaxLineLength at the 64KB hard cap, a line just over the cap must fail with
// ErrLineTooLong (not bufio's ErrTooLong, and not a silent pass), and a line
// exactly at the cap must still parse — the pre-sized buffer keeps the
// scanner from growing an untracked array that escaped the pool's
// clear-on-return regime.
func TestScannerLineAtHardCapFailsClosed(t *testing.T) {
	cfg := DefaultConfig()
	cfg.LimitsConfig.MaxLineLength = 65536
	cfg.LimitsConfig.MaxValueLength = 65536 // the value must be allowed to fill the line

	// Exactly at the cap: legal, parses.
	okLine := "KEY=" + strings.Repeat("a", 65536-4) + "\n"
	if _, err := UnmarshalMapWithConfig(cfg, okLine, FormatEnv); err != nil {
		t.Fatalf("line exactly at MaxLineLength: error = %v, want nil", err)
	}

	// One byte over: rejected with the line-limit error.
	overLine := "KEY=" + strings.Repeat("a", 65536-4+1) + "\n"
	_, err := UnmarshalMapWithConfig(cfg, overLine, FormatEnv)
	if !errors.Is(err, ErrLineTooLong) {
		t.Errorf("line over MaxLineLength: error = %v, want ErrLineTooLong", err)
	}
}

// ============================================================================
// Marshal write-side bounds and round-trip
// ============================================================================

// TestMarshalRejectsOverHardLimitKeys pins the marshal write-side key
// ceiling: an all-underscore key far beyond HardMaxKeyLength would drive
// unbounded nesting recursion (uncatchable fatal stack overflow) and could
// not round-trip through the loader's own key limits (SEC-06).
func TestMarshalRejectsOverHardLimitKeys(t *testing.T) {
	longKey := strings.Repeat("A_", internal.HardMaxKeyLength) // 2× the hard limit
	for _, format := range []FileFormat{FormatEnv, FormatJSON, FormatYAML} {
		_, err := Marshal(map[string]string{longKey: "v"}, format)
		if err == nil {
			t.Errorf("Marshal(Format %v) accepted a %d-byte key", format, len(longKey))
			continue
		}
		var merr *MarshalError
		if !errors.As(err, &merr) {
			t.Errorf("Marshal(Format %v) error = %T, want *MarshalError", format, err)
		}
	}
}

// TestMarshalJSONRejectsInvalidUTF8 pins the JSON value gate: encoding/json
// rewrites invalid UTF-8 to U+FFFD, so a Marshal→load cycle would silently
// return a different value. The YAML writer is byte-transparent and keeps
// accepting such values.
func TestMarshalJSONRejectsInvalidUTF8(t *testing.T) {
	m := map[string]string{"BAD": "v\xFF\xFElue"}
	if _, err := Marshal(m, FormatJSON); err == nil {
		t.Error("Marshal(FormatJSON) accepted an invalid-UTF-8 value")
	}
	if _, err := Marshal(m, FormatYAML); err != nil {
		t.Errorf("Marshal(FormatYAML) error = %v, want nil (byte-transparent writer)", err)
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

// panickingMarshaler implements Marshaler with a panicking callback.
type panickingMarshaler struct{}

func (panickingMarshaler) MarshalEnv() ([]byte, error) {
	panic("user marshaler exploded")
}

// TestMarshalerPanicContained pins the panic contract for the Marshaler
// interface: user callback panics surface as an error, never a crash.
func TestMarshalerPanicContained(t *testing.T) {
	_, err := MarshalStruct(panickingMarshaler{})
	if err == nil {
		t.Fatal("MarshalStruct returned nil error despite a panicking Marshaler")
	}
	if !strings.Contains(err.Error(), "panicked") {
		t.Errorf("error = %v, want a panic-containment message", err)
	}
}

// TestStructMarshalCollisionDetected pins the mergeStructKeys gate: a
// sibling A_B field next to a nested A struct used to resolve by field
// declaration order with the losers vanishing silently — the same collision
// class the file flatteners reject loudly.
func TestStructMarshalCollisionDetected(t *testing.T) {
	type inner struct {
		B string `env:"B"`
	}
	type collide struct {
		A   inner  `env:"A"`
		A_B string `env:"A_B"`
	}
	if _, err := Marshal(collide{A: inner{B: "nested"}, A_B: "tagged"}); err == nil {
		t.Fatal("struct marshal silently overwrote a colliding flattened key")
	}
	// Non-colliding structs keep marshaling.
	type ok struct {
		A     inner  `env:"A"`
		Other string `env:"OTHER"`
	}
	if _, err := Marshal(ok{A: inner{B: "nested"}, Other: "v"}); err != nil {
		t.Errorf("non-colliding struct marshal error = %v", err)
	}
}

// TestBigFloatLeafPlatformConsistent pins the exact-integer range guard in
// formatFloatLeaf/inferJSONType: outside float64's exact-integer range the
// float→int64 conversion was implementation-defined (INT64_MIN wrap on
// amd64, saturation on arm64), so 2^63-scale literals rendered differently
// per platform. One rendering is now guaranteed everywhere.
func TestBigFloatLeafPlatformConsistent(t *testing.T) {
	m, err := UnmarshalMap(`{"TS": 9223372036854775807}`, FormatJSON)
	if err != nil {
		t.Fatalf("UnmarshalMap error = %v", err)
	}
	if got := m["TS"]; got != "9223372036854776000" {
		t.Errorf("TS = %q, want the platform-independent shortest float64 rendering", got)
	}
}

// TestNonFiniteFloatRejection pins the non-finite float contract at all
// three boundaries — scalar getter, slice getter and struct mapping.
// strconv.ParseFloat accepts the literal spellings "inf"/"NaN" without an
// error while out-of-range numerals return ErrRange: both spellings of the
// same malformed condition must behave like a validation failure everywhere.
func TestNonFiniteFloatRejection(t *testing.T) {
	t.Run("scalar_getter_falls_back_to_default", func(t *testing.T) {
		for _, s := range []string{"inf", "-Inf", "NaN", "+Infinity", "1e999"} {
			if _, err := parseFloat64(s); err == nil {
				t.Errorf("parseFloat64(%q) = nil error, want a validation error", s)
			}
		}
		for _, s := range []string{"1.5", "-0.25", "1e3"} {
			if _, err := parseFloat64(s); err != nil {
				t.Errorf("parseFloat64(%q) error = %v, want nil", s, err)
			}
		}

		// Accessor contract: a non-finite stored value falls back to the
		// default like any other malformed value.
		cfg := DefaultConfig()
		cfg.FileConfig.Filenames = nil
		loader, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		defer func() { _ = loader.Close() }()
		if err := loader.Set("RATE", "inf"); err != nil {
			t.Fatalf("Set(RATE) error = %v", err)
		}
		if got := loader.GetFloat64("RATE", 1.5); got != 1.5 {
			t.Errorf("GetFloat64(RATE) = %v, want the default 1.5 (inf is malformed)", got)
		}
	})

	t.Run("slice_getter_rejects_non_finite_elements", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.FileConfig.Filenames = nil
		cfg.FileConfig.OverwriteExisting = true
		loader, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		defer func() { _ = loader.Close() }()

		for _, v := range []string{"inf,1.0", "nan", "+Inf,-Inf"} {
			if err := loader.Set("RATE", v); err != nil {
				t.Fatalf("Set(%q) error = %v (ValidateValue is a content check)", v, err)
			}
			got := GetSliceFrom[float64](loader, "RATE")
			if len(got) != 0 {
				t.Errorf("GetSlice[float64](%q) = %v, want empty (default) — non-finite leaked into the slice", v, got)
			}
		}
		// Finite values keep working.
		if err := loader.Set("RATE", "1.5,2"); err != nil {
			t.Fatalf("Set finite error = %v", err)
		}
		if got := GetSliceFrom[float64](loader, "RATE"); len(got) != 2 || got[0] != 1.5 {
			t.Errorf("GetSlice[float64](finite) = %v, want [1.5 2]", got)
		}
	})

	t.Run("struct_mapping_rejects_non_finite", func(t *testing.T) {
		type target struct {
			F64 float64
			F32 float32
			Arr []float64
		}

		for _, bad := range []string{"inf", "-Inf", "NaN", "+Infinity"} {
			var v target
			if err := UnmarshalInto(map[string]string{"F64": bad}, &v); err == nil {
				t.Errorf("UnmarshalInto(F64=%q) error = nil, want a conversion error", bad)
			}
			var v2 target
			if err := UnmarshalInto(map[string]string{"F32": bad}, &v2); err == nil {
				t.Errorf("UnmarshalInto(F32=%q) error = nil, want a conversion error", bad)
			}
		}

		// Finite float32 overflow was already ErrRange via ParseFloat's
		// bitSize — keep that contract pinned alongside the new check.
		var v target
		if err := UnmarshalInto(map[string]string{"F32": "1e39"}, &v); err == nil {
			t.Error(`UnmarshalInto(F32="1e39") error = nil, want ErrRange`)
		}

		// Well-formed finite values still parse, including the slice path.
		var ok target
		if err := UnmarshalInto(map[string]string{"F64": "1.5", "F32": "2.25", "ARR": "1,-2.5,0.75"}, &ok); err != nil {
			t.Fatalf("UnmarshalInto(finite values) error = %v, want nil", err)
		}
		if ok.F64 != 1.5 || ok.F32 != 2.25 || len(ok.Arr) != 3 || ok.Arr[1] != -2.5 {
			t.Errorf("unexpected parsed values: %+v", ok)
		}
		var badSlice target
		if err := UnmarshalInto(map[string]string{"ARR": "1,inf"}, &badSlice); err == nil {
			t.Error(`UnmarshalInto(Arr="1,inf") error = nil, want a conversion error`)
		}
	})
}

// TestValueMaxLengthMatchesErrInvalidValue pins the sentinel contract:
// Loader.Set documents ErrInvalidValue for value-content rejections, but an
// oversized value produced a rule ("max_length") that matched no sentinel —
// callers classifying rejections misrouted length violations.
func TestValueMaxLengthMatchesErrInvalidValue(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FileConfig.Filenames = nil
	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = loader.Close() }()

	err = loader.Set("BIG", strings.Repeat("a", DefaultMaxValueLength+1))
	if err == nil {
		t.Fatal("oversized Set accepted")
	}
	if !errors.Is(err, ErrInvalidValue) {
		t.Errorf("errors.Is(err, ErrInvalidValue) = false for a value-length rejection (err = %v)", err)
	}
	// A KEY length rejection must stay matched by ErrInvalidKey, not the
	// value sentinel.
	err = loader.Set(strings.Repeat("K", DefaultMaxKeyLength+1), "v")
	if err == nil {
		t.Fatal("oversized key Set accepted")
	}
	if !errors.Is(err, ErrInvalidKey) || errors.Is(err, ErrInvalidValue) {
		t.Errorf("key-length rejection sentinel routing wrong: IsInvalidKey=%v IsInvalidValue=%v",
			errors.Is(err, ErrInvalidKey), errors.Is(err, ErrInvalidValue))
	}
}

// ============================================================================
// YAML lexer and parser regressions
// ============================================================================

// TestYAMLInlineJSONEscapeNewlineRejected pins the lexer fix: inside a
// plain scalar's inline JSON region, a backslash before a line break is not
// a supported continuation — it previously swallowed the newline, storing a
// raw LF in the value and desyncing token line numbers.
func TestYAMLInlineJSONEscapeNewlineRejected(t *testing.T) {
	doc := "k: {\"a\\\n b\": 1}\nnext: v\n"
	if _, err := UnmarshalMap(doc, FormatYAML); err == nil {
		t.Error("UnmarshalMap(FormatYAML) accepted an escaped line break inside an inline JSON string")
	}
}

// TestYAMLLineNumbersStaySynced guards the companion invariant: tokens after
// a multi-line-looking region must still report their true line.
func TestYAMLLineNumbersStaySynced(t *testing.T) {
	doc := "k: {\"a\": 1}\nnext: &badanchor\n"
	_, err := UnmarshalMap(doc, FormatYAML)
	if err == nil {
		t.Skip("anchor rejection not applicable")
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Errorf("error = %v, want the failure reported at line 2", err)
	}
}

// TestYAMLQuotedValueWithColonSpaceNamesTheCause pins the diagnostic fix:
// a line like KEY="a: b" (no 'key: ' separator, value containing ": ") is
// invalid YAML and must stay rejected, but the error must name the actual
// cause instead of advising the user to quote an already-quoted value.
func TestYAMLQuotedValueWithColonSpaceNamesTheCause(t *testing.T) {
	_, err := UnmarshalMap(`KEY="a: b"`, FormatYAML)
	if err == nil {
		t.Fatal(`UnmarshalMap accepted KEY="a: b" (invalid YAML: plain scalar containing ': ')`)
	}
	if !strings.Contains(err.Error(), "a plain scalar containing ': ' is invalid YAML") {
		t.Errorf("error = %v, want the ': '-in-plain-scalar guidance", err)
	}
}

// TestYAMLQuotedFragmentSemantics pins that the key-scan index did not
// change tokenization: a fragment line still loads exactly as before,
// quoted values containing ": " stay values, and flow-embedded JSON in a
// value is not misread as a key.
func TestYAMLQuotedFragmentSemantics(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		key  string
		want string
	}{
		{name: "flow_embedded_json_stays_value", doc: `key: g_state={"i_l": 0}` + "\n", key: "KEY", want: `g_state={"i_l": 0}`},
		{name: "quoted_value_with_colon", doc: `k: "a: b"` + "\n", key: "K", want: "a: b"},
		{name: "url_colons_as_data", doc: "url: http://host:8080/path\n", key: "URL", want: "http://host:8080/path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := UnmarshalMap(tt.doc, FormatYAML)
			if err != nil || m[tt.key] != tt.want {
				t.Errorf("m = %v, err = %v; want %s=%q", m, err, tt.key, tt.want)
			}
		})
	}
}

// TestYAMLUnmatchedDedentRejected pins the strict dedent rule: a column
// matching no enclosing level is malformed YAML that yaml.v3 and PyYAML
// reject; the previous leniency pushed a fresh intermediate level and
// silently re-parented the key INSIDE the enclosing map a reader sees it
// outside of — a namespace-smuggling vector.
func TestYAMLUnmatchedDedentRejected(t *testing.T) {
	_, err := UnmarshalMap("a:\n  b: 1\n c: 2\n", FormatYAML)
	if err == nil {
		t.Fatal("unmatched dedent accepted; key silently re-parented into 'a'")
	}
	if !strings.Contains(err.Error(), "enclosing indentation level") {
		t.Errorf("error = %v, want the dedent guidance", err)
	}
	// Matched dedents keep loading.
	m, err := UnmarshalMap("root:\n  nested:\n    deep: v\n  back: here\n", FormatYAML)
	if err != nil || m["ROOT_NESTED_DEEP"] != "v" || m["ROOT_BACK"] != "here" {
		t.Errorf("matched dedents: m = %v, err = %v", m, err)
	}
}

// TestYAMLQuotedFragmentLineLinear guards the per-line key-scan index: a
// line holding many quoted scalars and no later separator previously made
// the dispatch re-scan the whole remainder per token (O(N·L), CWE-407 —
// measured 0.88s CPU for this exact document at default limits). The index
// makes it linear (~milliseconds); the budget sits far above the linear cost
// and far below the quadratic cost so a regression trips without flaking on
// slow machines.
func TestYAMLQuotedFragmentLineLinear(t *testing.T) {
	doc := strings.Repeat(`a: `+strings.Repeat(`"x" `, 16383)+"\n", 13)
	start := time.Now()
	_, _ = UnmarshalMap(doc, FormatYAML)
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("quoted-fragment document took %v (input %d bytes); key-scan index regressed to quadratic", elapsed, len(doc))
	}
}

// TestYAMLTabOnlyLinesLinear pins the lexer's cached content-after verdict: a
// document of whitespace-only tab lines used to cost T²/2 byte comparisons
// per line (each tab re-scanned to end of line), burning seconds of CPU at
// default limits with no error raised. The timing guard has a generous
// margin so a loaded machine cannot flake it.
func TestYAMLTabOnlyLinesLinear(t *testing.T) {
	var b strings.Builder
	b.WriteString("a: 1\n")
	for i := 0; i < 400; i++ {
		b.WriteString(strings.Repeat("\t", 8000))
		b.WriteString("\n")
	}
	doc := b.String()

	start := time.Now()
	_, err := UnmarshalMap(doc, FormatYAML)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("tab-only whitespace document: error = %v, want nil (whitespace lines carry no structure)", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("parsing %d tab-only lines took %v — the quadratic content-scan likely regressed", 400, elapsed)
	}

	// Semantics unchanged: a tab BEFORE content is still a loud error.
	if _, err := UnmarshalMap("a: 1\n\tb: 2\n", FormatYAML); err == nil {
		t.Error("tab before content accepted; want the tab-in-indentation error")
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

// TestNullValueWithInlineCommentIsConsistent pins the AllowYamlSyntax type
// probe fix: a trailing comment must not change the stored type of
// null/~ values (previously "K=null" stored "" but "K=null # c" stored the
// literal "null").
func TestNullValueWithInlineCommentIsConsistent(t *testing.T) {
	cfg := DefaultConfig()
	cfg.AllowYamlSyntax = true

	got, err := UnmarshalMapWithConfig(cfg, "K=null # note\nM=~ # note\nB=true # note", FormatEnv)
	if err != nil {
		t.Fatalf("UnmarshalMapWithConfig() error = %v", err)
	}
	if got["K"] != "" {
		t.Errorf("K = %q, want \"\" (null with comment must classify like bare null)", got["K"])
	}
	if got["M"] != "" {
		t.Errorf("M = %q, want \"\" (~ with comment)", got["M"])
	}
	if got["B"] != "true" {
		t.Errorf("B = %q, want \"true\" (bool with comment)", got["B"])
	}
}

// ============================================================================
// JSON flatten gates
// ============================================================================

// TestJSONCaseFoldCollisionRejected pins the flat fast-path fix: two
// DISTINCT raw keys that uppercase-fold onto the same flat key ({"a_b",
// "A_B"}) used to merge silently with the winner picked by Go map iteration
// order — attacker-controllable nondeterminism that also bypassed the
// documented always-on ErrDuplicateKey collision check (the dup pre-scan
// compares raw keys). The fast path must hand the shape to the tree walk,
// whose canonical error fires deterministically.
func TestJSONCaseFoldCollisionRejected(t *testing.T) {
	t.Run("flat_collision_rejected_deterministically", func(t *testing.T) {
		for i := 0; i < 20; i++ {
			_, err := UnmarshalMap(`{"a_b":"first","A_B":"second"}`, FormatJSON)
			if err == nil {
				t.Fatalf("run %d: case-fold collision accepted (silent merge restored)", i)
			}
			if !errors.Is(err, ErrDuplicateKey) {
				t.Fatalf("run %d: error = %v, want ErrDuplicateKey", i, err)
			}
		}
	})

	t.Run("tree_collision_errors_identically", func(t *testing.T) {
		if _, err := UnmarshalMap(`{"a_b":1,"A":{"b":2}}`, FormatJSON); !errors.Is(err, ErrDuplicateKey) {
			t.Errorf("nested collision error = %v, want ErrDuplicateKey", err)
		}
	})

	t.Run("distinct_keys_keep_loading", func(t *testing.T) {
		m, err := UnmarshalMap(`{"a_b":"1","a_c":"2"}`, FormatJSON)
		if err != nil || m["A_B"] != "1" || m["A_C"] != "2" {
			t.Errorf("distinct keys m = %v, err = %v; want both preserved", m, err)
		}
	})
}

// TestJSONRootScalarRejected pins the root-shape gate: a bare scalar root
// is valid JSON but not a configuration document; it previously loaded as
// an EMPTY map, letting a service pointed at the wrong file start up
// silently unconfigured. Root arrays (indexed keys) and empty objects keep
// working.
func TestJSONRootScalarRejected(t *testing.T) {
	for _, doc := range []string{`"hello"`, `42`, `true`, `null`, `3.14`} {
		if _, err := UnmarshalMap(doc, FormatJSON); err == nil {
			t.Errorf("root scalar %s accepted; want a loud root-shape error", doc)
		}
	}
	m, err := UnmarshalMap(`["a","b"]`, FormatJSON)
	if err != nil || m["_0"] != "a" {
		t.Errorf("root array: m = %v, err = %v; want _0=a,_1=b", m, err)
	}
	m, err = UnmarshalMap(`{}`, FormatJSON)
	if err != nil || len(m) != 0 {
		t.Errorf("empty object: m = %v, err = %v; want empty map, nil error", m, err)
	}
}

// TestStructuredValidationDeterministicError pins the sorted validation
// pass: with several offending keys, the REPORTED key must be stable across
// runs (map iteration previously alternated the named key). The offending
// keys are both over MaxKeyLength (128 by default); sorted order names
// "AAAA..." first.
func TestStructuredValidationDeterministicError(t *testing.T) {
	longA := strings.Repeat("A", 129)
	longB := strings.Repeat("B", 129)
	doc := fmt.Sprintf(`{"%s":"1","%s":"2"}`, longA, longB)
	wantKey := "AAAA"
	for i := 0; i < 12; i++ {
		_, err := UnmarshalMap(doc, FormatJSON)
		if err == nil {
			t.Fatalf("run %d: over-length keys accepted", i)
		}
		// The offending key travels in ValidationError.Value (sanitized), not
		// in the Error() text; the sorted pass must always name the same one.
		var ve *ValidationError
		if !errors.As(err, &ve) {
			t.Fatalf("run %d: error = %v (%T), want *ValidationError", i, err, err)
		}
		if !strings.HasPrefix(ve.Value, wantKey) {
			t.Fatalf("run %d: rejected key = %q..., want the sorted-first key (%s...)", i, ve.Value, wantKey)
		}
	}
}

// TestFlattenEntryLimitFailsFast pins the in-flight flatten entry bound: a
// document whose FLAT result exceeds MaxVariables must fail with the same
// canonical error the post-flatten check raises (type and errors.Is target),
// instead of building the oversized map first.
func TestFlattenEntryLimitFailsFast(t *testing.T) {
	cfg := DefaultConfig()
	cfg.LimitsConfig.MaxVariables = 10

	// 30 distinct nested leaves flatten to 30 entries — over the limit.
	var b strings.Builder
	b.WriteString("root:\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "  k%d: %d\n", i, i)
	}
	_, err := UnmarshalMapWithConfig(cfg, b.String(), FormatYAML)
	if err == nil {
		t.Fatal("YAML document over MaxVariables accepted")
	}
	var ve *ValidationError
	if !errors.As(err, &ve) || ve.Rule != "max_variables" {
		t.Errorf("error = %T (%v), want *ValidationError with rule max_variables", err, err)
	}
	if !errors.Is(err, ErrMaxVariables) {
		t.Errorf("errors.Is(err, ErrMaxVariables) = false, want true")
	}

	// Same contract on the JSON path.
	var j strings.Builder
	j.WriteString(`{"root": {`)
	for i := 0; i < 30; i++ {
		if i > 0 {
			j.WriteString(",")
		}
		fmt.Fprintf(&j, `"k%d":%d`, i, i)
	}
	j.WriteString(`}}`)
	_, err = UnmarshalMapWithConfig(cfg, j.String(), FormatJSON)
	if !errors.As(err, &ve) || ve.Rule != "max_variables" {
		t.Errorf("JSON error = %T (%v), want *ValidationError with rule max_variables", err, err)
	}
}

// TestDuplicateKeyErrorMasksSensitiveKey pins SEC-005 parity on the
// duplicate-key error sites: the returned error named sensitive keys
// verbatim ("duplicate object key \"DATABASE_PASSWORD\"") while every other
// error field masks them with the fixed [MASKED] token.
func TestDuplicateKeyErrorMasksSensitiveKey(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FileConfig.Filenames = nil
	cfg.DuplicateKeyPolicy = DuplicateKeyError

	_, err := UnmarshalMapWithConfig(cfg, `{"DATABASE_PASSWORD":"a","DATABASE_PASSWORD":"b"}`, FormatJSON)
	if err == nil {
		t.Fatal("duplicate key accepted under DuplicateKeyError")
	}
	if strings.Contains(err.Error(), "DATABASE_PASSWORD") {
		t.Errorf("duplicate-key error leaks the sensitive key: %v", err)
	}
	if !strings.Contains(err.Error(), "[MASKED]") {
		t.Errorf("duplicate-key error = %v, want the masked key", err)
	}
}

// ============================================================================
// Stream decoder state contracts
// ============================================================================

// TestYAMLDecoderParseErrorSticky pins the stream-state contract split: a
// PARSE-level stream error parks the cursor mid-document, so the next Decode
// must replay the error instead of synthesizing a document from the rejected
// remainder. A validation-level failure still consumes its document (pinned
// by TestYAMLDecoderPerDocumentErrors).
func TestYAMLDecoderParseErrorSticky(t *testing.T) {
	// Document 2 fails at PARSE level ("stray scalar" is not a mapping
	// entry); the stream cursor parks at the offending token.
	dec, err := NewYAMLDecoder(strings.NewReader("a: 1\n---\nstray scalar\n---\nb: 2\n"))
	if err != nil {
		t.Fatalf("NewYAMLDecoder() error = %v", err)
	}
	defer func() { _ = dec.Close() }()

	if _, err := dec.Decode(); err != nil {
		t.Fatalf("Decode() #1 error = %v", err)
	}
	_, err2 := dec.Decode()
	if err2 == nil {
		t.Fatal("Decode() #2 on a stray-content document = nil, want a parse error")
	}
	// The failure is latched: the next Decode replays the SAME error instead
	// of re-parsing the leftover region (which previously synthesized
	// "documents" from text the pipeline had already rejected — the third
	// document 'b: 2' must never surface).
	m, err3 := dec.Decode()
	if err3 == nil {
		t.Fatal("Decode() #3 = nil, want the latched parse error")
	}
	if err3.Error() != err2.Error() {
		t.Errorf("Decode() #3 = %v, want the original parse error replayed (%v)", err3, err2)
	}
	if m != nil {
		t.Errorf("Decode() #3 returned a map (%v); a failed stream must yield no documents", m)
	}
}

// ============================================================================
// Containment and fail-closed boundaries
// ============================================================================

// nilFileFS is a FileSystem whose Open returns (nil, nil) — a malformed
// custom implementation. The loader must fail closed, not nil-panic.
type nilFileFS struct{ testFileSystem }

func (fs *nilFileFS) Open(name string) (File, error) { return nil, nil }

// TestNilFileFromCustomFileSystemFailsClosed pins the (nil, nil) guard on
// the load path: panic containment covers component method panics, but a
// nil RETURN VALUE must produce a FileError instead of crashing Stat.
func TestNilFileFromCustomFileSystemFailsClosed(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FileConfig.Filenames = nil // exercise LoadFiles, not New's auto-load
	cfg.ComponentConfig.FileSystem = &nilFileFS{testFileSystem: *newTestFileSystem()}

	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = loader.Close() }()

	var ferr *FileError
	err = loader.LoadFiles("config.env")
	if err == nil {
		t.Fatal("LoadFiles succeeded despite a nil file return")
	}
	if !errors.As(err, &ferr) {
		t.Errorf("error = %T, want *FileError", err)
	}
}

// failingSetenvFS is a FileSystem whose Setenv always fails, forcing Set's
// AutoApply path down its error branch.
type failingSetenvFS struct{ testFileSystem }

func (fs *failingSetenvFS) Setenv(key, value string) error {
	return errors.New("setenv refused")
}

// TestSetAutoApplyErrorNamesMaskedKey pins the error-message fix: Set's
// AutoApply failure must name the (masked) key the way applyLocked and
// Delete do, instead of a keyless "failed to set environment".
func TestSetAutoApplyErrorNamesMaskedKey(t *testing.T) {
	cfg := DefaultConfig()
	cfg.FileConfig.Filenames = nil
	cfg.FileConfig.AutoApply = true
	cfg.ComponentConfig.FileSystem = &failingSetenvFS{testFileSystem: *newTestFileSystem()}

	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = loader.Close() }()

	err = loader.Set("MY_KEY", "v")
	if err == nil {
		t.Fatal("Set succeeded despite a failing Setenv")
	}
	if !strings.Contains(err.Error(), "failed to set [MASKED]") {
		t.Errorf("error = %v, want the masked key named like applyLocked/Delete", err)
	}
}

// policyIgnoringParser is an EnvParser that skips ALL key validation — the
// shape a custom parser could take (custom parsers own their parsing, and
// nothing stopped one from returning policy keys straight into the store).
type policyIgnoringParser struct{}

func (policyIgnoringParser) Parse(_ io.Reader, _ string) (map[string]string, error) {
	return map[string]string{"APP_KEY": "v", "LD_PRELOAD": "evil"}, nil
}

// benignParser is policyIgnoringParser's control counterpart.
type benignParser struct{}

func (benignParser) Parse(_ io.Reader, _ string) (map[string]string, error) {
	return map[string]string{"APP_KEY": "v"}, nil
}

// registerCustomParserForTest installs p as the factory for format through
// the internal registry (RegisterParser is permanent) and returns a restore
// func that puts the PREVIOUS entry back. Delete-on-cleanup is not an option
// here: the slot may hold a built-in factory, and deleting it (plus the
// sticky hasCustom flag) silently breaks every later test that needs the
// built-in parser for that format.
func registerCustomParserForTest(t *testing.T, format FileFormat, p EnvParser) (restore func()) {
	t.Helper()
	globalParserRegistry.mu.Lock()
	defer globalParserRegistry.mu.Unlock()
	prev, had := globalParserRegistry.factories[format]
	globalParserRegistry.factories[format] = func(cfg Config, factory *ComponentFactory) (EnvParser, error) {
		return p, nil
	}
	globalParserRegistry.hasCustom.Store(true) // direct insertion: mirror RegisterParser's flag
	return func() {
		globalParserRegistry.mu.Lock()
		defer globalParserRegistry.mu.Unlock()
		if had {
			globalParserRegistry.factories[format] = prev
		} else {
			delete(globalParserRegistry.factories, format)
		}
	}
}

// TestLoaderBoundaryRejectsPolicyKeysFromCustomParser pins the loader-boundary
// policy re-check: every built-in parser enforces the allowed/forbidden key
// policy itself, but a REGISTERED custom parser returning policy keys must be
// stopped by the loader before anything reaches the store or the process
// environment. Validators without the ValidateKeyPolicy capability opt out
// (the same convention the structured parsers use).
func TestLoaderBoundaryRejectsPolicyKeysFromCustomParser(t *testing.T) {
	// Register a custom parser for FormatAuto (unknown extensions route there).
	restore := registerCustomParserForTest(t, FormatAuto, policyIgnoringParser{})
	defer restore()

	tfs := newTestFileSystem()
	tfs.files["app.custom"] = "irrelevant\n"
	cfg := DefaultConfig()
	cfg.FileConfig.Filenames = []string{"app.custom"}
	cfg.ComponentConfig.FileSystem = tfs

	loader, err := New(cfg)
	if err == nil {
		_ = loader.Close()
		t.Fatal("New() stored a policy key returned by a custom parser")
	}
	if !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("error = %v, want the forbidden-key security error", err)
	}

	// Control: the same parser without the policy key loads fine.
	restoreBenign := registerCustomParserForTest(t, FormatAuto, benignParser{})
	defer restoreBenign()

	tfs2 := newTestFileSystem()
	tfs2.files["app.custom"] = "irrelevant\n"
	cfg2 := DefaultConfig()
	cfg2.FileConfig.Filenames = []string{"app.custom"}
	cfg2.ComponentConfig.FileSystem = tfs2

	loader2, err := New(cfg2)
	if err != nil {
		t.Fatalf("New() rejected a benign custom parser: %v", err)
	}
	_ = loader2.Close()
}

// TestOneShotParseRejectsPolicyKeysFromCustomParser pins the parse-boundary
// policy re-check for the string-parse APIs: a registered custom parser
// returning policy keys (LD_PRELOAD) must fail the one-shot result the same
// way a Loader refuses to store it — the APIs promise the same semantics a
// Loader built from the same Config applies to a single loaded file. The
// check runs BEFORE the Prefix filter, so a document carrying a policy key
// fails closed even when the filter would have dropped it.
func TestOneShotParseRejectsPolicyKeysFromCustomParser(t *testing.T) {
	t.Run("UnmarshalMapWithConfig rejects the policy key", func(t *testing.T) {
		restore := registerCustomParserForTest(t, FormatEnv, policyIgnoringParser{})
		defer restore()

		m, err := UnmarshalMapWithConfig(DefaultConfig(), "irrelevant", FormatEnv)
		if err == nil {
			t.Fatalf("one-shot parse accepted policy keys from a custom parser: %v", m)
		}
		if !strings.Contains(err.Error(), "forbidden") {
			t.Errorf("error = %v, want the forbidden-key security error", err)
		}

		// Control: the benign parser passes with exactly its own key.
		restoreBenign := registerCustomParserForTest(t, FormatEnv, benignParser{})
		defer restoreBenign()
		m, err = UnmarshalMapWithConfig(DefaultConfig(), "irrelevant", FormatEnv)
		if err != nil {
			t.Fatalf("benign custom parser rejected: %v", err)
		}
		if m["APP_KEY"] != "v" || len(m) != 1 {
			t.Errorf("m = %v, want only APP_KEY=v", m)
		}

		// A Prefix filter that would have dropped LD_PRELOAD must not mask
		// the violation: the document fails closed, prefix or not.
		restorePolicy := registerCustomParserForTest(t, FormatEnv, policyIgnoringParser{})
		defer restorePolicy()
		cfg := DefaultConfig()
		cfg.Prefix = "APP_"
		if m, err := UnmarshalMapWithConfig(cfg, "irrelevant", FormatEnv); err == nil {
			t.Fatalf("policy key accepted when the Prefix filter would have dropped it: %v", m)
		}
	})

	t.Run("UnmarshalYAMLDocumentsWithConfig rejects the policy key", func(t *testing.T) {
		restore := registerCustomParserForTest(t, FormatYAML, policyIgnoringParser{})
		defer restore()

		docs, err := UnmarshalYAMLDocumentsWithConfig(DefaultConfig(), "irrelevant")
		if err == nil {
			t.Fatalf("multi-document parse accepted policy keys from a custom parser: %v", docs)
		}
		if !strings.Contains(err.Error(), "forbidden") {
			t.Errorf("error = %v, want the forbidden-key security error", err)
		}

		// Control: the benign parser passes.
		restoreBenign := registerCustomParserForTest(t, FormatYAML, benignParser{})
		defer restoreBenign()
		docs, err = UnmarshalYAMLDocumentsWithConfig(DefaultConfig(), "irrelevant")
		if err != nil {
			t.Fatalf("benign custom parser rejected: %v", err)
		}
		if len(docs) != 1 || docs[0]["APP_KEY"] != "v" {
			t.Errorf("docs = %v, want one document with APP_KEY=v", docs)
		}
	})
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

// TestPointerOSFileSystemKeepsSymlinkValidation pins the isOSFileSystem
// pointer-form fix: &OSFileSystem{} satisfies FileSystem (value-receiver
// methods) but the type assertion only matched the value form, silently
// downgrading the REAL OS file system to static-only path validation while
// Open still followed real-disk symlinks.
func TestPointerOSFileSystemKeepsSymlinkValidation(t *testing.T) {
	if !isOSFileSystem(OSFileSystem{}) {
		t.Error("isOSFileSystem(OSFileSystem{}) = false, want true")
	}
	if !isOSFileSystem(&OSFileSystem{}) {
		t.Fatal("isOSFileSystem(&OSFileSystem{}) = false — pointer form classified as injected; symlink validation silently disabled")
	}
	if !isOSFileSystem(resolveComponentFileSystem(&OSFileSystem{})) {
		t.Error("isOSFileSystem(wrapped pointer form) = false, want true")
	}
}
