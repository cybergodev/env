// Regression tests for the SEC-001 security audit fixes (2026-09-06) and the
// audit-hardening round. Each test pins one finding so a future refactor
// cannot silently reintroduce it. Root-package counterparts live in
// security_regression_test.go at the module root.

package internal

import (
	"bytes"
	"errors"
	"log"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestSanitizeKeyForLog pins the log-safety sanitizer: control characters
// (including newline, tab, CR and DEL) are stripped and over-length keys are
// capped; clean keys pass through byte-identical on the fast path.
func TestSanitizeKeyForLog(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"clean key passes through", "DB_HOST", "DB_HOST"},
		{"dotted key passes through", "APNEWS.COM", "APNEWS.COM"},
		{"newline stripped", "A\naction=set key=PATH success=true", "Aaction=set key=PATH success=true"},
		{"all control bytes stripped", "a\x00\x01\x1f\x7Fb", "ab"},
		{"tab is stripped too", "a\tb", "ab"},
		{"CR stripped", "a\rb", "ab"},
		{"multibyte UTF-8 passes through", "ключ", "ключ"},
		{
			"over-length key capped",
			strings.Repeat("A", maxAuditKeyLength+500),
			strings.Repeat("A", maxAuditKeyLength),
		},
		{
			"over-length key with newline capped and stripped",
			strings.Repeat("A", maxAuditKeyLength) + "\nBC",
			strings.Repeat("A", maxAuditKeyLength),
		},
		{"empty key stays empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SanitizeKeyForLog(tt.in); got != tt.want {
				t.Errorf("SanitizeKeyForLog(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestAuditorSanitizesInjectionKey verifies the boundary fix end to end: an
// unvalidated key carrying a newline that reaches Auditor.Log must not be
// able to forge a following record in the text rendering.
func TestAuditorSanitizesInjectionKey(t *testing.T) {
	var buf bytes.Buffer
	auditor := NewAuditor(NewLogHandler(log.New(&buf, "", 0)), nil, nil, true)

	forge := "X\naction=set key=PATH success=true reason=forged"
	if err := auditor.LogError(ActionParse, forge, "key does not match pattern"); err != nil {
		t.Fatalf("LogError() error = %v", err)
	}

	out := buf.String()
	if strings.Count(out, "\n") != 1 {
		t.Fatalf("audit output spans %d lines, want exactly 1 (no forged records):\n%s",
			strings.Count(out, "\n"), out)
	}
	if !strings.Contains(out, `key="Xaction=set key=PATH success=true reason=forged"`) {
		t.Errorf("sanitized key not rendered quoted as expected:\n%s", out)
	}
	if strings.Contains(out, "PATH success=true\n") {
		t.Errorf("forged record content present:\n%s", out)
	}
}

// TestAuditorClassifiesBeforeSanitizing pins the classification order: the
// sensitive flag is computed on the ORIGINAL key, where control bytes act as
// identifier boundaries for the anchored patterns. Sanitizing first would
// merge "DB\nPASS" into "DBPASS" (no boundary) and render the rejected
// password-ish key in clear instead of [MASKED].
func TestAuditorClassifiesBeforeSanitizing(t *testing.T) {
	var buf bytes.Buffer
	// Wire the PRODUCTION callbacks (the factory passes the internal IsKey /
	// MaskValue pair via the root IsSensitiveKey/MaskValue exports);
	// NewAuditor's nil-callback default classifies nothing.
	auditor := NewAuditor(NewLogHandler(log.New(&buf, "", 0)), IsKey, MaskValue, true)
	if err := auditor.LogError(ActionParse, "DB\nPASS", "key rejected"); err != nil {
		t.Fatalf("LogError() error = %v", err)
	}
	if !strings.Contains(buf.String(), `key="[MASKED]"`) {
		t.Errorf("audit output = %q, want the masked key (classification must precede sanitization)", buf.String())
	}
}

// TestValidationErrorValueMaskedAndSanitized pins the ValidationError.Value
// pipeline: mask on the original, then strip every control character — the
// caller-readable field must carry neither sensitive spans nor newlines.
func TestValidationErrorValueMaskedAndSanitized(t *testing.T) {
	v := NewValidator(ValidatorConfig{})
	// Fails the key pattern; the key text embeds two k=value pairs and a
	// newline (a "key" a crafted structured document could produce).
	err := v.ValidateKey("A=password\nsecret=1")
	if err == nil {
		t.Fatal("ValidateKey accepted a key with a newline")
	}
	var verr *ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("error = %T, want *ValidationError", err)
	}
	if strings.ContainsAny(verr.Value, "\n\r\t") {
		t.Errorf("Value = %q, want control-free", verr.Value)
	}
	if !strings.Contains(verr.Value, "[MASKED]") {
		t.Errorf("Value = %q, want the embedded sensitive pairs masked", verr.Value)
	}
}

// TestSEC01_StructIntoDoesNotLeakValue verifies that struct-field conversion
// failures report the field and reason without echoing the offending value:
// raw strconv/time errors embed the input (e.g. `parsing "<secret>"`), which
// reached callers of ParseInto/UnmarshalInto/UnmarshalStruct.
func TestSEC01_StructIntoDoesNotLeakValue(t *testing.T) {
	const secret = "s3cr3t-PIN-9876"
	tests := []struct {
		name       string
		data       string // offending input for K; "" means the secret
		field      any
		wantReason string // non-empty: the error must keep the reason text
	}{
		{"int", "", &struct {
			F int `env:"K"`
		}{}, ""},
		{"uint", "", &struct {
			F uint `env:"K"`
		}{}, ""},
		{"float", "", &struct {
			F float64 `env:"K"`
		}{}, ""},
		{"bool", "", &struct {
			F bool `env:"K"`
		}{}, ""},
		{"duration", "", &struct {
			F time.Duration `env:"K"`
		}{}, ""},
		{"int_slice", "", &struct {
			F []int `env:"K"`
		}{}, ""},
		// Out-of-range keeps the failure reason but still drops the value.
		{"int8_out_of_range", "300", &struct {
			F int8 `env:"K"`
		}{}, "out of range"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.data
			if in == "" {
				in = secret
			}
			err := StructInto(map[string]string{"K": in}, reflect.ValueOf(tt.field).Elem(), "")
			if err == nil {
				t.Fatal("expected conversion error")
			}
			if strings.Contains(err.Error(), in) {
				t.Errorf("error message leaks raw value: %v", err)
			}
			var me *MarshalError
			if !errors.As(err, &me) {
				t.Errorf("want *MarshalError, got %T: %v", err, err)
			}
			if tt.wantReason != "" && !strings.Contains(err.Error(), tt.wantReason) {
				t.Errorf("error = %v, want it to keep the %q reason", err, tt.wantReason)
			}
		})
	}
}

// TestSEC02_YAMLTokenCap verifies Tokenize fails fast at HardMaxYAMLTokens
// instead of materializing an unbounded token slice (~56 bytes per token —
// a 2 MB file of "a\n" lines previously allocated ~640 MB before any
// MaxVariables check could run).
func TestSEC02_YAMLTokenCap(t *testing.T) {
	// "a\n" yields 2 tokens per 2 bytes; HardMaxYAMLTokens/2+1 lines cross the cap.
	input := strings.Repeat("a\n", HardMaxYAMLTokens/2+1)
	lexer := newYAMLLexer([]byte(input))
	_, err := lexer.tokenizeInto(nil)
	lexer.release()
	if err == nil {
		t.Fatal("expected token cap error")
	}
	var ye *YAMLError
	if !errors.As(err, &ye) {
		t.Fatalf("want *YAMLError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "token count") {
		t.Errorf("error should mention token count: %v", err)
	}
}

// TestSEC04_MaskInStringSanitizesPatterns verifies MaskInString masks
// key=value secret pairs in addition to truncating long input. The
// truncation-boundary rows were ported from the removed TestMaskInString
// (sensitive_test.go) with exact expectations.
func TestSEC04_MaskInStringSanitizesPatterns(t *testing.T) {
	tests := []struct{ input, want string }{
		{"password=hunter2", "password=[MASKED]"},
		{"api_key=sk-123", "api_key=[MASKED]"},
		{"plain value", "plain value"},
		// Exactly maxLen (50) characters is unchanged...
		{strings.Repeat("b", 50), strings.Repeat("b", 50)},
		// ...while anything longer is cut to 47 characters plus "...".
		{strings.Repeat("a", 100), strings.Repeat("a", 47) + "..."},
	}
	for _, tt := range tests {
		if got := MaskInString(tt.input); got != tt.want {
			t.Errorf("MaskInString(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// TestSEC05_RequiredMessageNotEchoed verifies the file-supplied ${VAR:?msg}
// text is not copied into the ExpansionError (Chain field or Error text).
func TestSEC05_RequiredMessageNotEchoed(t *testing.T) {
	e := NewExpander(ExpanderConfig{
		MaxDepth: 5,
		Lookup:   func(string) (string, bool) { return "", false },
		Mode:     ModeAll,
	})
	_, err := e.Expand("${MISSING_VAR:?leak-me}")
	if err == nil {
		t.Fatal("expected ExpansionError")
	}
	var ee *ExpansionError
	if !errors.As(err, &ee) {
		t.Fatalf("want *ExpansionError, got %T: %v", err, err)
	}
	if ee.Kind != ExpansionRequiredKind {
		t.Errorf("kind = %v, want ExpansionRequiredKind", ee.Kind)
	}
	if strings.Contains(ee.Chain, "leak-me") || strings.Contains(err.Error(), "leak-me") {
		t.Errorf("file-supplied :? message leaked: chain=%q err=%v", ee.Chain, err)
	}
}

// TestSEC003_HashKeyNonPositiveShards pins the defensive total-function
// contract for HashKey: a non-positive shard count returns 0 instead of
// panicking on the modulo path. All production callers pass power-of-two
// constants (8, 32), so this is a latent-input guard, but the function is
// widely reachable and must never be a panic primitive.
func TestSEC003_HashKeyNonPositiveShards(t *testing.T) {
	for _, shards := range []int{0, -1, -32} {
		if got := HashKey("KEY", shards); got != 0 {
			t.Errorf("HashKey(%q, %d) = %d, want 0", "KEY", shards, got)
		}
	}
	// Sanity: valid shard counts keep working in both hash branches.
	for _, shards := range []int{8, 32} {
		if got := HashKey("KEY", shards); int(got) >= shards {
			t.Errorf("HashKey(%q, %d) = %d, out of range", "KEY", shards, got)
		}
	}
	if got := HashKey("a.b.c", 7); int(got) >= 7 { // non-power-of-two modulo path
		t.Errorf("HashKey(%q, 7) = %d, out of range", "a.b.c", got)
	}
}

// TestSEC06_MarshalRejectsUnsafeKeys verifies both emitters refuse keys
// that would change tokenization when the output is re-parsed, instead of
// emitting corrupted or injectable documents. Keys are never escaped — the
// parsers do not support quoted keys — so rejection is the only safe
// behavior.
func TestSEC06_MarshalRejectsUnsafeKeys(t *testing.T) {
	tests := []struct {
		name   string
		m      map[string]string
		format MarshalFormat
	}{
		{"env key with newline", map[string]string{"A\nB=INJECTED": "1"}, FormatEnv},
		{"env key with =", map[string]string{"A=B": "1"}, FormatEnv},
		{"env key with :", map[string]string{"A:B": "1"}, FormatEnv},
		{"env comment key", map[string]string{"#A": "1"}, FormatEnv},
		{"env export-prefixed key", map[string]string{"export X": "1"}, FormatEnv},
		{"env empty key", map[string]string{"": "1"}, FormatEnv},
		{"env padded key", map[string]string{" A": "1"}, FormatEnv},
		{"yaml key with newline", map[string]string{"A\nB": "1"}, FormatYAML},
		{"yaml key colon+space", map[string]string{"A: B": "1"}, FormatYAML},
		{"yaml key trailing colon", map[string]string{"A:": "1"}, FormatYAML},
		{"yaml comment key", map[string]string{"A #c": "1"}, FormatYAML},
		{"yaml dash-prefixed key", map[string]string{"- A": "1"}, FormatYAML},
		{"json key with space", map[string]string{"A B": "1"}, FormatJSON},
		{"json key with =", map[string]string{"A=B": "1"}, FormatJSON},
		{"json empty key", map[string]string{"": "1"}, FormatJSON},
		{"json bracket key", map[string]string{"A[0]": "1"}, FormatJSON},
		{"json pure-digit key", map[string]string{"123": "1"}, FormatJSON},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := MarshalEnvAs(tt.m, tt.format, true)
			if err == nil {
				t.Fatalf("MarshalEnvAs succeeded, want error; output: %q", out)
			}
			var me *MarshalError
			if !errors.As(err, &me) || me.Field != "key" {
				t.Errorf("want MarshalError{Field: key}, got %T: %v", err, err)
			}
		})
	}

	// Keys that survive a re-parse are still accepted in both formats.
	// "A#B" is excluded: the YAML writer rejects it because the loader's
	// structured key grammar (IsValidJSONKey) would reject it on reload, and
	// the .env writer rejects it because the .env parser's key pattern
	// (^[A-Za-z][A-Za-z0-9_]*$) would — both writers now agree with their
	// reader (SEC-06).
	envSafe := map[string]string{"GOOD_KEY": "v", "KEY_2": "h"}
	if _, err := MarshalEnvAs(envSafe, FormatEnv, true); err != nil {
		t.Errorf("MarshalEnvAs(FormatEnv) rejected safe keys: %v", err)
	}
	yamlSafe := map[string]string{"GOOD_KEY": "v", "cache.hosts.0": "h", "user@example": "u"}
	if _, err := MarshalEnvAs(yamlSafe, FormatYAML, true); err != nil {
		t.Errorf("MarshalEnvAs(FormatYAML) rejected safe keys: %v", err)
	}
	// JSON accepts the loader's own key space (IsValidJSONKey).
	jsonSafe := map[string]string{"GOOD_KEY": "v", "cache.hosts.0": "h", "user@example": "u"}
	if _, err := MarshalEnvAs(jsonSafe, FormatJSON, true); err != nil {
		t.Errorf("MarshalEnvAs(FormatJSON) rejected safe keys: %v", err)
	}
}

// TestNewJSONHandlerNilWriterFailsSafe pins the nil-writer fallback: the
// constructor previously accepted a nil io.Writer and the first Log then
// panicked (contained by the Auditor, fatal when the handler is used
// directly).
func TestNewJSONHandlerNilWriterFailsSafe(t *testing.T) {
	h := NewJSONHandler(nil)
	if err := h.Log(Event{Action: ActionSet, Key: "K", Reason: "test", Success: true}); err != nil {
		t.Fatalf("Log with nil-fallback writer error = %v", err)
	}
}
