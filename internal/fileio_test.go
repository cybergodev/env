package internal

import (
	"errors"
	"strings"
	"testing"
)

// TestMarshalEnv_ValueEscaping pins escapeValueToBuilder's quoting rules via
// the public MarshalEnv path (single-key map; each output line is "K=<escaped>\n").
func TestMarshalEnv_ValueEscaping(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"simple value", "simple", "simple"},
		{"value with space", "value with space", `"value with space"`},
		{"value with newline", "line1\nline2", `"line1\nline2"`},
		{"value with carriage return", "a\rb", `"a\rb"`},
		{"value with tab", "col1\tcol2", `"col1\tcol2"`},
		{"value with quote", `say "hello"`, `"say \"hello\""`},
		{"value with hash", "value#comment", `"value#comment"`},
		// BOUNDARY: a single quote triggers quoting but needs no escaping —
		// only the double quote is special inside the double-quoted grammar.
		{"value with single quote", "it's", `"it's"`},
		// A lone backslash neither triggers quoting nor is escaped.
		{"value with backslash only", `path\to\file`, `path\to\file`},
		// BOUNDARY: once quoting is on (here: by the space), a backslash IS
		// escaped, so the value re-parses to the same bytes.
		{"backslash escaped when quoted", `path\to file`, `"path\\to file"`},
		{"empty value", "", `""`},
		// BOUNDARY: values the YAML reader coerces to "" on reload ("null",
		// "~") are quoted even though they contain no special character.
		{"yaml null coerces to quoted", "null", `"null"`},
		{"yaml tilde coerces to quoted", "~", `"~"`},
		// SEC-009: dollar references are quoted and escaped so a Marshal→Load
		// round trip does not re-expand them.
		{"value with dollar ref", "cost $5", `"cost \$5"`},
		{"value with braced ref", "${HOME}/app", `"\${HOME}/app"`},
		{"bare dollar", "$", `"\$"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := MarshalEnv(map[string]string{"K": tt.input}, false)
			if err != nil {
				t.Errorf("MarshalEnv() error = %v", err)
				return
			}
			if want := "K=" + tt.expected + "\n"; result != want {
				t.Errorf("MarshalEnv() = %q, want %q", result, want)
			}
		})
	}
}

func TestMarshalEnv(t *testing.T) {
	tests := []struct {
		name     string
		input    map[string]string
		sorted   bool
		contains []string
	}{
		{
			name: "simple map",
			input: map[string]string{
				"KEY1": "value1",
				"KEY2": "value2",
			},
			sorted:   false,
			contains: []string{"KEY1=value1", "KEY2=value2"},
		},
		{
			name:     "empty map",
			input:    map[string]string{},
			sorted:   false,
			contains: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := MarshalEnv(tt.input, tt.sorted)
			if err != nil {
				t.Errorf("MarshalEnv() error = %v", err)
				return
			}
			for _, c := range tt.contains {
				if !strings.Contains(result, c) {
					t.Errorf("MarshalEnv() should contain %q, got %q", c, result)
				}
			}
		})
	}
}

// TestMarshalEnv_KeyValidation pins the SEC-06 key-validation arms of
// validateEnvKeyForMarshal through the public MarshalEnv path (previously
// never triggered by any test): keys that would change tokenization on a
// re-parse fail the marshal before any output is produced.
func TestMarshalEnv_KeyValidation(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{"empty key", "", true},
		{"key with equals sign", "A=B", true},
		{"key with colon", "A:B", true},
		{"key with control character", "BAD\x00KEY", true},
		{"key starts with hash", "#COMMENT", true},
		{"export prefix", "export PATH", true},
		{"leading space", " KEY", true},
		{"trailing space", "KEY ", true},
		// The reader's own grammar is the final gate: a key the .env loader
		// rejects must not be emitted, or the writer produces files this
		// library refuses to load (SEC-06). Interior spaces, dots, hyphens
		// and '@' all fail ^[A-Za-z][A-Za-z0-9_]*$ on reload.
		{"interior space", "BAD KEY", true},
		{"dotted key", "apnews.com", true},
		{"hyphenated key", "api-key", true},
		{"at-sign key", "user@host", true},
		{"leading digit", "1KEY", true},
		{"plain key", "GOOD_KEY", false},
		{"key with digits", "KEY_2", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := MarshalEnv(map[string]string{tt.key: "v"}, false)
			if (err != nil) != tt.wantErr {
				t.Fatalf("MarshalEnv(key=%q) error = %v, wantErr %v", tt.key, err, tt.wantErr)
			}
			var marshalErr *MarshalError
			if tt.wantErr && !errors.As(err, &marshalErr) {
				t.Errorf("MarshalEnv(key=%q) error = %T, want *MarshalError", tt.key, err)
			}
		})
	}
}

// TestMarshalEnv_NilMap pins the nil-map contract: no keys, no error, empty
// output.
func TestMarshalEnv_NilMap(t *testing.T) {
	result, err := MarshalEnv(nil, false)
	if err != nil {
		t.Fatalf("MarshalEnv(nil) error = %v, want nil", err)
	}
	if result != "" {
		t.Errorf("MarshalEnv(nil) = %q, want empty string", result)
	}
}

// TestMarshalSorted pins the sorted=true key ordering for the .env and YAML
// writers through one table (both marshal funcs share the
// func(map[string]string, bool) (string, error) shape; the JSON encoder
// sorts keys itself).
func TestMarshalSorted(t *testing.T) {
	tests := []struct {
		name    string
		marshal func(map[string]string, bool) (string, error)
	}{
		{"MarshalEnv", MarshalEnv},
		{"marshalToYAML", marshalToYAML},
	}

	input := map[string]string{
		"Z_KEY": "z",
		"A_KEY": "a",
		"M_KEY": "m",
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.marshal(input, true)
			if err != nil {
				t.Fatalf("%s(sorted) error = %v", tt.name, err)
			}

			// Verify order: A should appear before M before Z. The YAML
			// writer nests underscore keys ("A:\n  KEY: a"), so the flat
			// spellings below only exist in the .env output — for YAML the
			// top-level container keys carry the order.
			aKey, mKey, zKey := "A_KEY", "M_KEY", "Z_KEY"
			if tt.name == "marshalToYAML" {
				aKey, mKey, zKey = "A:\n", "M:\n", "Z:\n"
			}
			aIdx := strings.Index(result, aKey)
			mIdx := strings.Index(result, mKey)
			zIdx := strings.Index(result, zKey)
			if aIdx < 0 || mIdx < 0 || zIdx < 0 {
				t.Fatalf("output missing expected keys: %q", result)
			}
			if aIdx >= mIdx || mIdx >= zIdx {
				t.Errorf("keys not in sorted order: A=%d, M=%d, Z=%d", aIdx, mIdx, zIdx)
			}
		})
	}
}

// ============================================================================
// MarshalEnvAs Tests (Multi-format Marshal)
// ============================================================================

func TestMarshalEnvAs(t *testing.T) {
	input := map[string]string{
		"APP_NAME": "myapp",
		"APP_PORT": "8080",
		"DEBUG":    "true",
	}

	t.Run("dotenv format", func(t *testing.T) {
		result, err := MarshalEnvAs(input, FormatEnv, false)
		if err != nil {
			t.Errorf("MarshalEnvAs() error = %v", err)
			return
		}
		if !strings.Contains(result, "APP_NAME=myapp") {
			t.Errorf("expected .env format, got: %s", result)
		}
	})

	// SEC-06 value-side gate: control bytes outside the escape vocabulary
	// cannot survive a re-parse — the writer must reject them at the marshal
	// site instead of emitting output the loader would refuse.
	t.Run("dotenv rejects non-representable control byte", func(t *testing.T) {
		_, err := MarshalEnvAs(map[string]string{"K": "a\x01b"}, FormatEnv, false)
		var me *MarshalError
		if !errors.As(err, &me) {
			t.Fatalf("MarshalEnvAs(control byte) error = %v (%T), want *MarshalError", err, err)
		}
		if !strings.Contains(me.Message, "control byte") {
			t.Errorf("MarshalError.Message = %q, want a control-byte explanation", me.Message)
		}
	})

	t.Run("dotenv dollar value stays quoted and round-trips", func(t *testing.T) {
		out, err := MarshalEnvAs(map[string]string{"K": "pa$ss"}, FormatEnv, false)
		if err != nil {
			t.Fatalf("MarshalEnvAs($) error = %v", err)
		}
		if !strings.Contains(out, `K="pa\$ss"`) {
			t.Errorf("output %q does not quote-and-escape the dollar", out)
		}
	})

	t.Run("json format", func(t *testing.T) {
		result, err := MarshalEnvAs(input, FormatJSON, false)
		if err != nil {
			t.Errorf("MarshalEnvAs() error = %v", err)
			return
		}
		if !strings.Contains(result, `"APP"`) || !strings.Contains(result, `"NAME"`) {
			t.Errorf("expected JSON format with nested structure, got: %s", result)
		}
	})

	t.Run("yaml format", func(t *testing.T) {
		result, err := MarshalEnvAs(input, FormatYAML, false)
		if err != nil {
			t.Errorf("MarshalEnvAs() error = %v", err)
			return
		}
		if !strings.Contains(result, "APP:\n  NAME: myapp") {
			t.Errorf("expected nested YAML structure, got: %s", result)
		}
	})

	t.Run("invalid format", func(t *testing.T) {
		_, err := MarshalEnvAs(input, MarshalFormat(99), false)
		if err == nil {
			t.Error("expected error for invalid format")
		}
	})
}

// ============================================================================
// JSON Marshal Tests
// ============================================================================

func TestMarshalToJSON(t *testing.T) {
	tests := []struct {
		name     string
		input    map[string]string
		sorted   bool
		contains []string
	}{
		{
			name:     "empty map",
			input:    map[string]string{},
			sorted:   false,
			contains: []string{"{}"},
		},
		{
			name: "simple flat map",
			input: map[string]string{
				"NAME": "test",
				"PORT": "8080",
			},
			sorted:   false,
			contains: []string{`"NAME"`, `"test"`, `"PORT"`, `8080`},
		},
		{
			name: "nested keys",
			input: map[string]string{
				"DB_HOST": "localhost",
				"DB_PORT": "5432",
			},
			sorted:   false,
			contains: []string{`"DB"`, `"HOST"`, `"localhost"`},
		},
		{
			name: "boolean values",
			input: map[string]string{
				"DEBUG":   "true",
				"VERBOSE": "false",
			},
			sorted:   false,
			contains: []string{`"DEBUG"`, `true`, `"VERBOSE"`, `false`},
		},
		{
			name: "numeric values",
			input: map[string]string{
				"COUNT": "42",
				"RATIO": "3.14",
			},
			sorted:   false,
			contains: []string{`"COUNT"`, `42`, `"RATIO"`, `3.14`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := marshalToJSON(tt.input, tt.sorted)
			if err != nil {
				t.Errorf("marshalToJSON() error = %v", err)
				return
			}
			for _, c := range tt.contains {
				if !strings.Contains(string(result), c) {
					t.Errorf("marshalToJSON() should contain %q, got %s", c, result)
				}
			}
		})
	}
}

func TestInferJSONType(t *testing.T) {
	tests := []struct {
		input    string
		expected interface{}
	}{
		{"true", true},
		{"false", false},
		// "null" is NOT typed: JSON null reloads as "" (NullAsEmpty), so
		// converting would silently rewrite the value on a Marshal→load
		// cycle. It stays a string, like non-canonical number spellings.
		{"null", "null"},
		{"42", int64(42)},
		{"3.14", float64(3.14)},
		{"hello", "hello"},
		{"", ""},
		// Non-canonical spellings round-trip as strings (M-6): typing them
		// re-rendered "007" as 7 and "1.50" as 1.5 — silent mutation.
		{"007", "007"},
		{"1.50", "1.50"},
		{"1e3", "1e3"},
		{"+5", "+5"},
		{"-0", "-0"},
		// BOUNDARY: 2^64 overflows ParseInt, but its shortest float64
		// rendering is 18446744073709552000 — not the input spelling — so
		// the canonical-form rule keeps it a string (no silent mutation).
		{"18446744073709551616", "18446744073709551616"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := inferJSONType(tt.input)
			if result != tt.expected {
				t.Errorf("inferJSONType(%q) = %v (%T), want %v (%T)",
					tt.input, result, result, tt.expected, tt.expected)
			}
		})
	}
}

// TestMarshalToYAML_KeyValidation pins the SEC-06 arms of
// validateYAMLKeyForMarshal through the public marshalToYAML path — the YAML
// twin of TestMarshalEnv_KeyValidation: keys that would change tokenization
// on a re-parse (comment-starting '#', a ':' that terminates the key token,
// array-item prefixes, edge whitespace) fail the marshal before any output
// is produced.
func TestMarshalToYAML_KeyValidation(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{"empty key", "", true},
		{"key starts with hash", "#COMMENT", true},
		{"hash after space", "A #B", true},
		{"colon at end of key", "A:", true},
		{"colon followed by tab", "A:\tB", true},
		{"array-item prefix", "- ITEM", true},
		{"leading space", " KEY", true},
		{"trailing space", "KEY ", true},
		// Syntactically plain, but the loader's structured key grammar
		// (IsValidJSONKey) rejects them on re-parse — so they must not be
		// emitted either (SEC-06: writer and reader agree on the key space).
		{"interior colon", "A:B", true},
		{"interior hash", "A#B", true},
		{"space inside key", "A B", true},
		{"plus sign", "A+B", true},
		// Loader-legal keys pass.
		{"plain key", "GOOD_KEY", false},
		{"dotted key", "cache.hosts.0", false},
		{"hyphenated key", "api-key", false},
		{"at-sign key", "user@example", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := marshalToYAML(map[string]string{tt.key: "v"}, false)
			if (err != nil) != tt.wantErr {
				t.Fatalf("marshalToYAML(key=%q) error = %v, wantErr %v", tt.key, err, tt.wantErr)
			}
			var marshalErr *MarshalError
			if tt.wantErr && !errors.As(err, &marshalErr) {
				t.Errorf("marshalToYAML(key=%q) error = %T, want *MarshalError", tt.key, err)
			}
		})
	}
}

// TestSetNestedValue_UnsortedConflictKeepsData pins the bidirectional
// conflict hardening: whichever order unsorted keys arrive in, neither the
// scalar nor the nested subtree is lost. (The public Marshal paths always
// sort, where the scalar prefix key lands first and the longer key falls
// back to the flat form — this exercises the hardened unsorted path.)
func TestSetNestedValue_UnsortedConflictKeepsData(t *testing.T) {
	for _, order := range [][2]string{{"A_B_C", "A_B"}, {"A_B", "A_B_C"}} {
		result := make(map[string]interface{})
		values := map[string]string{"A_B": "scalar", "A_B_C": "deep"}
		for _, k := range order {
			setNestedValue(result, k, values[k])
		}

		scalar := ""
		if outer, ok := result["A"].(map[string]interface{}); ok {
			if v, ok := outer["B"].(string); ok {
				scalar = v
			}
		}
		if scalar == "" {
			if v, ok := result["A_B"].(string); ok {
				scalar = v
			}
		}
		if scalar != "scalar" {
			t.Errorf("order %v: scalar lost (result=%v)", order, result)
		}

		deep := ""
		if outer, ok := result["A"].(map[string]interface{}); ok {
			if mid, ok := outer["B"].(map[string]interface{}); ok {
				if v, ok := mid["C"].(string); ok {
					deep = v
				}
			}
		}
		if deep == "" {
			if v, ok := result["A_B_C"].(string); ok {
				deep = v
			}
		}
		if deep != "deep" {
			t.Errorf("order %v: deep value lost (result=%v)", order, result)
		}
	}
}

// TestMarshalJSONRoundTripPreservesValues pins the M-6 rule end to end: a
// value is typed as JSON number/bool only when the canonical re-rendering
// equals the input string, so Marshal→FlattenJSON returns every value
// unchanged. Previously "007"→7, "1.50"→1.5 and "null"→null silently
// mutated the values on reload.
func TestMarshalJSONRoundTripPreservesValues(t *testing.T) {
	m := map[string]string{
		"VER":   "1.50",
		"PAD":   "007",
		"LABEL": "null",
		"N":     "42",
		"F":     "0.1",
		"B":     "true",
	}
	out, err := MarshalEnvAs(m, FormatJSON, true)
	if err != nil {
		t.Fatalf("MarshalEnvAs error = %v", err)
	}
	back, err := FlattenJSON([]byte(out), defaultJSONCfg())
	if err != nil {
		t.Fatalf("FlattenJSON error = %v", err)
	}
	for k, v := range m {
		if back[k] != v {
			t.Errorf("round-trip[%q] = %q, want %q", k, back[k], v)
		}
	}
}

// ============================================================================
// YAML Marshal Tests
// ============================================================================

func TestMarshalToYAML(t *testing.T) {
	tests := []struct {
		name     string
		input    map[string]string
		sorted   bool
		contains []string
	}{
		{
			name:     "empty map",
			input:    map[string]string{},
			sorted:   false,
			contains: []string{},
		},
		{
			name: "simple map",
			input: map[string]string{
				"NAME": "test",
				"PORT": "8080",
			},
			sorted: false,
			// Numeric strings are quoted so the value round-trips as a string
			// (an unquoted 8080 would still parse back to "8080", but bool/null
			// scalars would be coerced — the quoting rule is uniform).
			contains: []string{"NAME: test", `PORT: "8080"`},
		},
		{
			name: "sorted output",
			input: map[string]string{
				"Z_KEY": "z",
				"A_KEY": "a",
			},
			sorted:   true,
			contains: []string{"A:\n  KEY: a", "Z:\n  KEY: z"},
		},
		{
			name: "value with special chars",
			input: map[string]string{
				"MESSAGE": "hello: world",
			},
			sorted:   false,
			contains: []string{`MESSAGE: "hello: world"`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := marshalToYAML(tt.input, tt.sorted)
			if err != nil {
				t.Errorf("marshalToYAML() error = %v", err)
				return
			}
			for _, c := range tt.contains {
				if !strings.Contains(string(result), c) {
					t.Errorf("marshalToYAML() should contain %q, got %s", c, result)
				}
			}
		})
	}
}

func TestEscapeYAMLValue(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"simple", "simple", "simple"},
		{"empty", "", `""`},
		{"has: colon", "has: colon", `"has: colon"`},
		{"has# hash", "has# hash", `"has# hash"`},
		{"has\n newline", "has\n newline", `"has\n newline"`},
		{"has \"quote\"", "has \"quote\"", `"has \"quote\""`},
		{"- starts with dash", "- starts with dash", `"- starts with dash"`},
		// Scalars the YAML reader would type-coerce on reparse are quoted so
		// the string value survives a Marshal→Unmarshal round trip.
		{"true", "true", `"true"`},
		{"null", "null", `"null"`},
		{"~", "~", `"~"`},
		{"42", "42", `"42"`},
		{"3.14", "3.14", `"3.14"`},
		// Trailing whitespace is stripped from plain scalars — quote it.
		{"trailing space", "trailing ", `"trailing "`},
		// Control characters trigger quoting and are escaped inside the
		// quoted scalar; a backslash is escaped only when quoting is on.
		{"carriage return", "a\rb", `"a\rb"`},
		{"tab", "a\tb", `"a\tb"`},
		{"backslash plus tab", "a\\b\t", `"a\\b\t"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := escapeYAMLValue(tt.input)
			if result != tt.expected {
				t.Errorf("escapeYAMLValue(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

// TestSetNestedValue_ConflictBranch covers the non-map intermediate
// conflict: once "A" holds a scalar, "A_B" cannot nest under it and is
// stored at the root under its full key instead.
func TestSetNestedValue_ConflictBranch(t *testing.T) {
	m := map[string]interface{}{}
	setNestedValue(m, "A", "1") // A becomes a scalar
	setNestedValue(m, "A_B", "2")

	if _, ok := m["A_B"]; !ok {
		t.Fatalf("A_B missing from result %v", m)
	}
	if _, ok := m["A"].(map[string]interface{}); ok {
		t.Error("A became a map, want it to stay a scalar")
	}
}

// TestEscapeYAMLValue_YAMLIndicatorStarts pins the writer-side SEC-06 fix:
// values starting with YAML indicator characters must be quoted. '&'/'*'/'!'
// are rejected outright by the library's own reader and '|'/'>' followed by
// EOL scan as block scalars, so an unquoted emit previously produced output
// that failed to reload (or silently reloaded as an empty value).
func TestEscapeYAMLValue_YAMLIndicatorStarts(t *testing.T) {
	for _, in := range []string{"&foo", "*ref", "!!str", "|", ">data", "%config", "@cmd", "`tick", ",lead", "?what", "...", ".env"} {
		got := escapeYAMLValue(in)
		if got == in {
			t.Errorf("escapeYAMLValue(%q) = %q, want it quoted (indicator start)", in, got)
		}
		if len(got) < 2 || got[0] != '"' || got[len(got)-1] != '"' {
			t.Errorf("escapeYAMLValue(%q) = %q, want a double-quoted scalar", in, got)
		}
	}
}

// TestMarshalYAMLRoundTrip_IndicatorStarts pins the SEC-06 round trip end to
// end: every emitted document must load back to the same map through this
// library's own YAML reader, including values starting with indicators.
func TestMarshalYAMLRoundTrip_IndicatorStarts(t *testing.T) {
	m := map[string]string{
		"SVC":     "&foo",
		"ALIAS":   "*ref",
		"TAG":     "!!str",
		"BLOCK":   "|",
		"FOLD":    ">",
		"DIR":     "%config",
		"DOCEND":  "...",
		"DOTFILE": ".env",
		"QMARK":   "?what",
		"COMMA":   ",lead",
		"AT":      "@cmd",
		"TICK":    "`tick",
	}
	out, err := MarshalEnvAs(m, FormatYAML, true)
	if err != nil {
		t.Fatalf("MarshalEnvAs(YAML) error = %v", err)
	}
	value, err := ParseYAML([]byte(out), 10)
	if err != nil {
		t.Fatalf("re-parse error = %v (output:\n%s)", err, out)
	}
	flat, err := FlattenYAML(value, defaultFlattenCfg())
	if err != nil {
		t.Fatalf("FlattenYAML error = %v", err)
	}
	for k, v := range m {
		if flat[k] != v {
			t.Errorf("round-trip[%q] = %q, want %q (output:\n%s)", k, flat[k], v, out)
		}
	}
}

// TestMarshalJSON_NonJSONFloatsStayStrings pins the inferJSONType guard:
// ParseFloat accepts Inf/NaN spellings that json.Marshal rejects, so they
// must stay strings — previously one exotic value failed the whole marshal.
func TestMarshalJSON_NonJSONFloatsStayStrings(t *testing.T) {
	for _, in := range []string{"+Inf", "-Inf", "Inf", "NaN", "nan"} {
		if v := inferJSONType(in); !isStringKind(v) {
			t.Errorf("inferJSONType(%q) = %v (%T), want string", in, v, v)
		}
	}
	m := map[string]string{"X": "+Inf", "Y": "NaN"}
	out, err := MarshalEnvAs(m, FormatJSON, true)
	if err != nil {
		t.Fatalf("MarshalEnvAs(JSON) error = %v; Inf/NaN spellings must marshal as strings", err)
	}
	back, err := FlattenJSON([]byte(out), defaultJSONCfg())
	if err != nil {
		t.Fatalf("FlattenJSON error = %v", err)
	}
	if back["X"] != "+Inf" || back["Y"] != "NaN" {
		t.Errorf("round-trip = (%q, %q), want (+Inf, NaN)", back["X"], back["Y"])
	}
}

// isStringKind reports whether v is the interface's string branch.
func isStringKind(v any) bool {
	_, ok := v.(string)
	return ok
}

// TestInferJSONType_BigIntegerStaysString pins the float64 round-trip guard:
// integers beyond float64's exact-integer range (±2^53 — nanosecond
// timestamps) must stay STRINGS, because the JSON reader decodes every
// number into float64 and would silently rewrite them on reload.
func TestInferJSONType_BigIntegerStaysString(t *testing.T) {
	for _, value := range []string{
		"9007199254740993",    // 2^53+1: float64 rounds to ...992
		"1730000000123456789", // nanosecond timestamp
	} {
		if got := inferJSONType(value); got != value {
			t.Errorf("inferJSONType(%q) = %v (%T), want the string kept verbatim", value, got, got)
		}
	}
	// In-range integers still type.
	if got := inferJSONType("12345"); got != int64(12345) {
		t.Errorf("inferJSONType(\"12345\") = %v (%T), want int64(12345)", got, got)
	}
}

// TestMarshalStructuredRejectsControlBytes pins the value-side SEC-06 gate on
// the JSON and YAML writers: bytes the loader's badCharTable rejects must
// fail the marshal, not produce output the library refuses to load (and, for
// YAML, not leak raw control bytes to third-party parsers).
func TestMarshalStructuredRejectsControlBytes(t *testing.T) {
	for _, format := range []MarshalFormat{FormatJSON, FormatYAML, FormatEnv} {
		_, err := MarshalEnvAs(map[string]string{"K": "a\x01b"}, format, false)
		var me *MarshalError
		if !errors.As(err, &me) {
			t.Errorf("format %v: MarshalEnvAs(control byte) error = %v (%T), want *MarshalError", format, err, err)
			continue
		}
		if !strings.Contains(me.Message, "control byte") {
			t.Errorf("format %v: MarshalError.Message = %q, want a control-byte explanation", format, me.Message)
		}
	}
	// 0x7F (DEL) is in badCharTable and must be rejected by every writer too.
	for _, format := range []MarshalFormat{FormatJSON, FormatYAML, FormatEnv} {
		if _, err := MarshalEnvAs(map[string]string{"K": "a\x7Fb"}, format, false); err == nil {
			t.Errorf("format %v: MarshalEnvAs(0x7F) error = nil, want *MarshalError", format)
		}
	}
	// Tab/newline/CR pass the gate in every format (each writer represents
	// them losslessly).
	for _, format := range []MarshalFormat{FormatJSON, FormatYAML, FormatEnv} {
		if _, err := MarshalEnvAs(map[string]string{"K": "a\tb"}, format, false); err != nil {
			t.Errorf("format %v: MarshalEnvAs(tab) error = %v, want nil", format, err)
		}
	}
}
