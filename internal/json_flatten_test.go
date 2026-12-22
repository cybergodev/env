package internal

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// ============================================================================
// JSON Flatten Tests
// ============================================================================

// defaultJSONCfg returns the standard flatten configuration used by most
// cases; individual cases override fields as needed.
func defaultJSONCfg() JSONFlattenConfig {
	return JSONFlattenConfig{
		KeyDelimiter:     "_",
		ArrayIndexFormat: "underscore",
		NullAsEmpty:      true,
		NumberAsString:   true,
		BoolAsString:     true,
		MaxDepth:         10,
	}
}

func TestFlattenJSON(t *testing.T) {
	longKey := strings.Repeat("K", 70)

	depth2 := defaultJSONCfg()
	depth2.MaxDepth = 2
	dupError := defaultJSONCfg()
	dupError.DuplicateKey = DuplicateKeyError
	dupFirst := defaultJSONCfg()
	dupFirst.DuplicateKey = DuplicateKeyFirstWins
	dupLast := defaultJSONCfg()
	dupLast.DuplicateKey = DuplicateKeyLastWins

	tests := []struct {
		name        string
		input       string
		cfg         JSONFlattenConfig
		want        map[string]string // keys asserted when non-nil
		wantLen     int               // expected len(result); -1 skips the check
		wantErr     bool
		wantJSONErr bool   // error must unwrap to *JSONError
		wantMsg     string // error text must contain this fragment
		wantErrPath string // *JSONError.Path must equal this ("" skips)
		check       func(t *testing.T, result map[string]string)
	}{
		{
			name:    "empty input yields empty map",
			input:   "",
			cfg:     defaultJSONCfg(),
			wantLen: 0,
		},
		{
			// The root pre-scan rejects the whole document before any
			// decoding; distinct from the container-loop propagation case.
			name:        "root depth pre-scan rejects deep document",
			input:       `{"a":{"b":{"c":1}}}`,
			cfg:         depth2,
			wantErr:     true,
			wantJSONErr: true,
		},
		{
			name:        "flat-key collision rejects document",
			input:       `{"a_b": 1, "a": {"b": 2}}`,
			cfg:         defaultJSONCfg(),
			wantErr:     true,
			wantJSONErr: true,
		},
		{
			// An empty object key has no storable flat name: at the root a
			// scalar entry would silently vanish and a map entry's children
			// would merge into the root namespace. Rejected loudly, matching
			// the YAML parser's empty-mapping-key rejection.
			name:        "root empty key scalar rejects document",
			input:       `{"": "v"}`,
			cfg:         defaultJSONCfg(),
			wantErr:     true,
			wantJSONErr: true,
			wantMsg:     `empty object key at the document root`,
		},
		{
			name:        "root empty key map rejects document",
			input:       `{"": {"a": 1}}`,
			cfg:         defaultJSONCfg(),
			wantErr:     true,
			wantJSONErr: true,
			wantMsg:     `empty object key at the document root`,
		},
		{
			name:        "root empty key array rejects document",
			input:       `{"": ["x"]}`,
			cfg:         defaultJSONCfg(),
			wantErr:     true,
			wantJSONErr: true,
			wantMsg:     `empty object key at the document root`,
		},
		{
			name:        "nested empty key rejects document",
			input:       `{"a": {"": 1}}`,
			cfg:         defaultJSONCfg(),
			wantErr:     true,
			wantJSONErr: true,
			wantMsg:     `empty object key under "A"`,
			wantErrPath: "A",
		},
		{
			name:        "duplicate-key error policy pre-scan rejects",
			input:       `{"KEY": 1, "KEY": 2}`,
			cfg:         dupError,
			wantErr:     true,
			wantJSONErr: true,
		},
		{
			name:        "first-wins policy rejects JSON duplicates explicitly",
			input:       `{"KEY": 1, "KEY": 2}`,
			cfg:         dupFirst,
			wantErr:     true,
			wantJSONErr: true,
		},
		{
			name:    "last-wins policy accepts JSON duplicates",
			input:   `{"KEY": 1, "KEY": 2}`,
			cfg:     dupLast,
			want:    map[string]string{"KEY": "2"},
			wantLen: 1,
		},
		{
			// Root scalars are rejected loudly: a bare scalar is valid JSON but
			// not a configuration document, and silently flattening it to an
			// EMPTY map let a service pointed at the wrong file start up
			// unconfigured. Root arrays keep minting _0/_1 keys (next case).
			name:        "root scalar rejected",
			input:       `"hello"`,
			cfg:         defaultJSONCfg(),
			wantErr:     true,
			wantJSONErr: true,
		},
		{
			name:        "root null rejected",
			input:       `null`,
			cfg:         defaultJSONCfg(),
			wantErr:     true,
			wantJSONErr: true,
		},
		{
			name:        "root bool rejected",
			input:       `true`,
			cfg:         defaultJSONCfg(),
			wantErr:     true,
			wantJSONErr: true,
		},
		{
			name:        "root number rejected",
			input:       `42`,
			cfg:         defaultJSONCfg(),
			wantErr:     true,
			wantJSONErr: true,
		},
		{
			name:    "root array yields indexed items",
			input:   `["a", "b", "c"]`,
			cfg:     defaultJSONCfg(),
			wantLen: 3,
			check: func(t *testing.T, result map[string]string) {
				values := make(map[string]bool, len(result))
				for _, v := range result {
					values[v] = true
				}
				for _, want := range []string{"a", "b", "c"} {
					if !values[want] {
						t.Errorf("root array missing value %q (got %v)", want, result)
					}
				}
			},
		},
		{
			name:    "simple object",
			input:   `{"key1": "value1", "key2": "value2"}`,
			cfg:     defaultJSONCfg(),
			want:    map[string]string{"KEY1": "value1", "KEY2": "value2"},
			wantLen: 2,
		},
		{
			name:  "nested object",
			input: `{"database": {"host": "localhost", "port": 5432}}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"DATABASE_HOST": "localhost", "DATABASE_PORT": "5432"},
		},
		{
			name:  "array with underscore format",
			input: `{"items": ["one", "two", "three"]}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"ITEMS_0": "one", "ITEMS_1": "two", "ITEMS_2": "three"},
		},
		{
			name:  "array with bracket format",
			input: `{"items": ["a", "b", "c"]}`,
			cfg: func() JSONFlattenConfig {
				cfg := defaultJSONCfg()
				cfg.ArrayIndexFormat = "bracket"
				return cfg
			}(),
			want: map[string]string{"ITEMS[0]": "a", "ITEMS[1]": "b", "ITEMS[2]": "c"},
		},
		{
			name: "array of objects",
			input: `{"servers": [
				{"host": "server1", "port": 8080},
				{"host": "server2", "port": 9090}
			]}`,
			cfg: defaultJSONCfg(),
			want: map[string]string{
				"SERVERS_0_HOST": "server1",
				"SERVERS_0_PORT": "8080",
				"SERVERS_1_HOST": "server2",
				"SERVERS_1_PORT": "9090",
			},
			wantLen: 4,
		},
		{
			name: "nested array",
			input: `{"matrix": [
				["a", "b"],
				["c", "d"]
			]}`,
			cfg:     defaultJSONCfg(),
			want:    map[string]string{"MATRIX_0_0": "a", "MATRIX_0_1": "b", "MATRIX_1_0": "c", "MATRIX_1_1": "d"},
			wantLen: 4,
		},
		{
			name:  "null as empty",
			input: `{"key": null}`,
			cfg: func() JSONFlattenConfig {
				cfg := defaultJSONCfg()
				cfg.NullAsEmpty = true
				return cfg
			}(),
			want: map[string]string{"KEY": ""},
		},
		{
			name:  "null preserved",
			input: `{"key": null}`,
			cfg: func() JSONFlattenConfig {
				cfg := defaultJSONCfg()
				cfg.NullAsEmpty = false
				return cfg
			}(),
			want: map[string]string{"KEY": "null"},
		},
		{
			name:  "true as string",
			input: `{"enabled": true}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"ENABLED": "true"},
		},
		{
			name:  "false as string",
			input: `{"enabled": false}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"ENABLED": "false"},
		},
		{
			name:  "integer",
			input: `{"count": 42}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"COUNT": "42"},
		},
		{
			name:  "float",
			input: `{"rate": 3.14}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"RATE": "3.14"},
		},
		{
			name:  "float as integer",
			input: `{"count": 42.0}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"COUNT": "42"},
		},
		{
			name:  "negative number",
			input: `{"temp": -10}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"TEMP": "-10"},
		},
		{
			// 1e21 actually distinguishes the two renderings (flatten_keys.go
			// float64 arm): NumberAsString off renders via %v, which keeps
			// the exponent ("1e+21"). An integer like 42 renders identically
			// either way and would pin nothing.
			name:  "number rendered when NumberAsString is off",
			input: `{"count": 1e21}`,
			cfg: func() JSONFlattenConfig {
				cfg := defaultJSONCfg()
				cfg.NumberAsString = false
				return cfg
			}(),
			want: map[string]string{"COUNT": "1e+21"},
		},
		{
			// Companion: with NumberAsString on, the same input goes through
			// FormatFloat('f', -1) — 1e21 overflows int64, so the whole-number
			// FormatInt shortcut does not apply and the value expands.
			name:  "large exponent rendered expanded when NumberAsString is on",
			input: `{"count": 1e21}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"COUNT": "1000000000000000000000"},
		},
		{
			// Unified empty-container semantics (M-4): a key present in the
			// document exists in the store as "" — mirroring null handling
			// and the YAML block form, instead of vanishing.
			name:  "empty object produces empty string",
			input: `{"empty": {}}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"EMPTY": ""},
		},
		{
			name:  "empty array produces empty string",
			input: `{"empty": []}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"EMPTY": ""},
		},
		{
			// An empty ROOT document stays keyless (the prefix guard).
			name:    "empty root object produces no entries",
			input:   `{}`,
			cfg:     defaultJSONCfg(),
			wantLen: 0,
		},
		{
			name:        "invalid JSON returns JSONError",
			input:       `{invalid json}`,
			cfg:         defaultJSONCfg(),
			wantErr:     true,
			wantJSONErr: true,
		},
		{
			// Boundary: depth == MaxDepth is accepted; only strictly deeper
			// documents fail. (The over-limit side is pinned by
			// TestFlattenJSON_DepthErrorPropagation, including the *JSONError
			// type and container-loop propagation.)
			name:  "max depth exact boundary succeeds",
			input: `{"a":{"b":1}}`,
			cfg: func() JSONFlattenConfig {
				cfg := defaultJSONCfg()
				cfg.MaxDepth = 3
				return cfg
			}(),
			want: map[string]string{"A_B": "1"},
		},
		{
			// Boundary: writeUpperASCII passes non-ASCII bytes through
			// unchanged (byte-level fold) and the delimiter joins the path
			// segments without altering them.
			name:  "unicode keys pass through with delimiter join",
			input: `{"数据库":{"主机":"x"}}`,
			cfg:   defaultJSONCfg(),
			want:  map[string]string{"数据库_主机": "x"},
		},
		{
			// Boundary: an unrecognized ArrayIndexFormat string is not an
			// error — buildFlatArrayIndex falls back to the underscore form
			// for anything that is not "bracket".
			name:  "unknown array index format falls back to underscore",
			input: `{"items": ["a"]}`,
			cfg: func() JSONFlattenConfig {
				cfg := defaultJSONCfg()
				cfg.ArrayIndexFormat = "roman"
				return cfg
			}(),
			want: map[string]string{"ITEMS_0": "a"},
		},
		{
			// Boundary: an empty KeyDelimiter concatenates path segments
			// with no separator (buildFlatKey writes the delimiter verbatim).
			name:  "empty key delimiter concatenates without separator",
			input: `{"a":{"b":"x"}}`,
			cfg: func() JSONFlattenConfig {
				cfg := defaultJSONCfg()
				cfg.KeyDelimiter = ""
				return cfg
			}(),
			want: map[string]string{"AB": "x"},
		},
		{
			name: "complex structure",
			input: `{
				"app": {
					"name": "myapp",
					"version": "1.0.0",
					"features": ["auth", "logging"]
				},
				"database": {
					"host": "localhost",
					"port": 5432
				}
			}`,
			cfg: defaultJSONCfg(),
			want: map[string]string{
				"APP_NAME":       "myapp",
				"APP_VERSION":    "1.0.0",
				"APP_FEATURES_0": "auth",
				"APP_FEATURES_1": "logging",
				"DATABASE_HOST":  "localhost",
				"DATABASE_PORT":  "5432",
			},
			wantLen: 6,
		},
		{
			// Boundary: combined key length crosses the builder fast-path
			// threshold for nested keys.
			name:    "long nested key",
			input:   fmt.Sprintf(`{"%s": {"nested": "value"}}`, longKey),
			cfg:     defaultJSONCfg(),
			wantLen: 1,
			check: func(t *testing.T, result map[string]string) {
				for k := range result {
					if len(k) < 70 {
						t.Errorf("expected key length >= 70, got %d: %q", len(k), k)
					}
				}
			},
		},
		{
			name:    "long key with bracket format uses builder path",
			input:   fmt.Sprintf(`{"%s": ["a", "b"]}`, longKey),
			cfg:     func() JSONFlattenConfig { cfg := defaultJSONCfg(); cfg.ArrayIndexFormat = "bracket"; return cfg }(),
			wantLen: 2,
			check: func(t *testing.T, result map[string]string) {
				values := make(map[string]bool, len(result))
				for k, v := range result {
					if !strings.Contains(k, "[") {
						t.Errorf("expected bracket in key %q", k)
					}
					values[v] = true
				}
				for _, want := range []string{"a", "b"} {
					if !values[want] {
						t.Errorf("missing value %q (got %v)", want, result)
					}
				}
			},
		},
		{
			name:    "long key with underscore format uses builder path",
			input:   fmt.Sprintf(`{"%s": ["a"]}`, longKey),
			cfg:     defaultJSONCfg(),
			wantLen: 1,
			check: func(t *testing.T, result map[string]string) {
				for k := range result {
					if len(k) < 70 {
						t.Errorf("expected key length >= 70, got %d: %q", len(k), k)
					}
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := FlattenJSON([]byte(tt.input), tt.cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("FlattenJSON() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if tt.wantJSONErr {
					var jsonErr *JSONError
					if !errors.As(err, &jsonErr) {
						t.Fatalf("error type = %T, want *JSONError", err)
					}
					if tt.wantErrPath != "" && jsonErr.Path != tt.wantErrPath {
						t.Errorf("JSONError.Path = %q, want %q", jsonErr.Path, tt.wantErrPath)
					}
				}
				if tt.wantMsg != "" && !strings.Contains(err.Error(), tt.wantMsg) {
					t.Errorf("error = %q, want containing %q", err, tt.wantMsg)
				}
				return
			}
			for key, exp := range tt.want {
				if result[key] != exp {
					t.Errorf("result[%q] = %q, want %q", key, result[key], exp)
				}
			}
			// wantLen defaults to len(want) so a row that lists expected keys
			// also pins the result size without repeating the count.
			wantLen := tt.wantLen
			if wantLen == 0 && len(tt.want) > 0 {
				wantLen = len(tt.want)
			}
			if len(result) != wantLen {
				t.Errorf("len(result) = %d, want %d (got keys: %v)", len(result), wantLen, keysOf(result))
			}
			if tt.check != nil {
				tt.check(t, result)
			}
		})
	}
}

// ============================================================================
// buildKey Tests (JSON)
// ============================================================================

func TestBuildKey_JSON(t *testing.T) {
	// Key construction is shared with the YAML flattener (flatten_keys.go);
	// these cases pin the JSON-side layout through the shared builders.
	tests := []struct {
		prefix   string
		key      string
		expected string
	}{
		{"", "key", "KEY"},
		{"APP", "key", "APP_KEY"},
		{"APP_DATABASE", "host", "APP_DATABASE_HOST"},
		{"", "lower", "LOWER"},
	}

	for _, tt := range tests {
		t.Run(tt.prefix+"_"+tt.key, func(t *testing.T) {
			result := buildFlatKey(tt.prefix, tt.key, "_")
			if result != tt.expected {
				t.Errorf("buildFlatKey(%q, %q) = %q, want %q", tt.prefix, tt.key, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// buildArrayIndex Tests (JSON)
// ============================================================================

func TestBuildArrayIndex_JSON(t *testing.T) {
	tests := []struct {
		name     string
		prefix   string
		index    int
		cfg      JSONFlattenConfig
		expected string
	}{
		{
			name:     "underscore format",
			prefix:   "ITEMS",
			index:    0,
			cfg:      JSONFlattenConfig{ArrayIndexFormat: "underscore", KeyDelimiter: "_"},
			expected: "ITEMS_0",
		},
		{
			name:     "bracket format",
			prefix:   "ITEMS",
			index:    5,
			cfg:      JSONFlattenConfig{ArrayIndexFormat: "bracket"},
			expected: "ITEMS[5]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildFlatArrayIndex(tt.prefix, tt.index, tt.cfg.KeyDelimiter, tt.cfg.ArrayIndexFormat)
			if result != tt.expected {
				t.Errorf("buildFlatArrayIndex(%q, %d) = %q, want %q", tt.prefix, tt.index, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// Depth Propagation, Pre-Scanner & Default-Branch Coverage
// ============================================================================

// TestFlattenJSON_EdgeCases pins the flatten boundary shapes in one suite:
// depth errors propagate out of both container loop shapes as *JSONError,
// nil input is not an error (it yields an empty map like an empty byte
// slice), and whitespace-only input flattens to an empty map like an empty
// file instead of surfacing a JSON syntax error (the GEN-001 consistency
// fix — the .env and YAML paths already treated whitespace-only input as
// empty).
func TestFlattenJSON_EdgeCases(t *testing.T) {
	t.Run("depth error propagation", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
		}{
			{"error propagates through map loops", `{"a":{"b":1}}`},
			{"error propagates through array loops", `[["x"]]`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cfg := defaultJSONCfg()
				cfg.MaxDepth = 2
				_, err := FlattenJSON([]byte(tt.input), cfg)
				if err == nil {
					t.Fatalf("FlattenJSON(%s) error = nil, want depth error", tt.input)
				}
				var jsonErr *JSONError
				if !errors.As(err, &jsonErr) {
					t.Errorf("error = %T, want *JSONError", err)
				}
			})
		}
	})

	t.Run("nil input yields empty map", func(t *testing.T) {
		result, err := FlattenJSON(nil, defaultJSONCfg())
		if err != nil {
			t.Fatalf("FlattenJSON(nil) error = %v, want nil", err)
		}
		if len(result) != 0 {
			t.Errorf("FlattenJSON(nil) = %v, want empty map", result)
		}
	})

	t.Run("whitespace-only yields empty map", func(t *testing.T) {
		for _, in := range []string{"", "\n", " \t\r\n", "   "} {
			result, err := FlattenJSON([]byte(in), defaultJSONCfg())
			if err != nil {
				t.Fatalf("FlattenJSON(%q) error = %v, want nil", in, err)
			}
			if len(result) != 0 {
				t.Errorf("FlattenJSON(%q) = %v, want empty map", in, result)
			}
		}
	})
}

// TestScanJSONLimits covers the pre-scanner in one table asserting ALL FOUR
// return values: the tolerance branches (negative nesting clamps to zero;
// string bodies, including escaped quotes, are skipped so brackets inside
// JSON strings never count), the node cap exercised via per-row caps, the
// node-count accounting the result-map capacity estimate is derived from
// (opening brackets, commas and colons count; closers and string contents do
// not), and the deepest-nesting return the flat fast path's gate reads.
func TestScanJSONLimits(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		maxDepth    int
		maxNodes    int
		wantDepth   bool
		wantNodes   bool
		wantCount   int
		wantNesting int
	}{
		{"unbalanced close clamps to zero", `{"a":1}]`, 64, HardMaxJSONNodes, false, false, 2, 1},
		{"bracket inside string ignored", `{"k": "a[b"}`, 64, HardMaxJSONNodes, false, false, 2, 1},
		{"escaped quote does not end string", `{"a\":\"b": 1}`, 64, HardMaxJSONNodes, false, false, 2, 1},
		// At maxDepth 5 the scan stops deepening once the budget is blown, so
		// maxNesting reports the clamped depth (5), not the true 6.
		{"deep real nesting detected", `[[[[[[1]]]]]]`, 5, HardMaxJSONNodes, true, false, 6, 5},
		// `[1,2,3]` = 1 opening bracket + 2 commas = 3 nodes.
		{"node cap exceeded", `[1,2,3]`, 64, 2, false, true, 3, 1},
		{"node cap exactly at limit ok", `[1,2,3]`, 64, 3, false, false, 3, 1},
		{"string contents must not count toward the node cap", `"[,,"`, 64, 2, false, false, 0, 0},
		{"empty object counts one node", `{}`, 64, HardMaxJSONNodes, false, false, 1, 1},
		{"brace plus colon", `{"a":1}`, 64, HardMaxJSONNodes, false, false, 2, 1},
		{"two colons plus comma", `{"a":1,"b":2}`, 64, HardMaxJSONNodes, false, false, 4, 1},
		{"string contents not counted", `{"a":"x:y,z"}`, 64, HardMaxJSONNodes, false, false, 2, 1},
		{"nested braces and colons", `{"a":{"b":1}}`, 64, HardMaxJSONNodes, false, false, 4, 2},
		{"empty input", ``, 64, HardMaxJSONNodes, false, false, 0, 0},
		{"array inside object", `{"a":1,"b":[1,2]}`, 64, HardMaxJSONNodes, false, false, 6, 2},
		{"triple nesting counted", `{"a":{"b":{"c":1}}}`, 64, HardMaxJSONNodes, false, false, 6, 3},
		{"brackets in string are not nesting", `{"s":"brackets [in] {strings}"}`, 64, HardMaxJSONNodes, false, false, 2, 1},
		{"scalar root", `42`, 64, HardMaxJSONNodes, false, false, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotDepth, gotNodes, gotCount, gotNesting := scanJSONLimits([]byte(tt.input), 0, tt.maxDepth, tt.maxNodes)
			if gotDepth != tt.wantDepth {
				t.Errorf("scanJSONLimits(%s) depthExceeded = %v, want %v", tt.input, gotDepth, tt.wantDepth)
			}
			if gotNodes != tt.wantNodes {
				t.Errorf("scanJSONLimits(%s) nodesExceeded = %v, want %v", tt.input, gotNodes, tt.wantNodes)
			}
			if gotCount != tt.wantCount {
				t.Errorf("scanJSONLimits(%s) nodeCount = %d, want %d", tt.input, gotCount, tt.wantCount)
			}
			if gotNesting != tt.wantNesting {
				t.Errorf("scanJSONLimits(%s) maxNesting = %d, want %d", tt.input, gotNesting, tt.wantNesting)
			}
		})
	}
}

// TestFlattenJSON_NodeCap (SEC-02): documents whose structural node count
// exceeds HardMaxJSONNodes are rejected by the pre-scan before
// json.Unmarshal materializes a parse tree disproportionate to the input.
func TestFlattenJSON_NodeCap(t *testing.T) {
	// Each "[]," contributes 2 nodes (open bracket + comma).
	input := "[" + strings.Repeat("[],", HardMaxJSONNodes/2+1) + "]"
	_, err := FlattenJSON([]byte(input), defaultJSONCfg())
	if err == nil {
		t.Fatal("expected node cap error")
	}
	var je *JSONError
	if !errors.As(err, &je) {
		t.Fatalf("want *JSONError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "node count") {
		t.Errorf("error should mention node count: %v", err)
	}
}

// TestFlattenValue_UnsupportedType pins flattenValue's terminal default
// branch with a type json.Unmarshal never produces.
func TestFlattenValue_UnsupportedType(t *testing.T) {
	err := flattenValue(complex128(1+2i), "K", defaultJSONCfg(), map[string]string{}, 0)
	if err == nil {
		t.Fatal("flattenValue(complex128) error = nil, want error")
	}
	var jsonErr *JSONError
	if !errors.As(err, &jsonErr) {
		t.Errorf("error = %T, want *JSONError", err)
	}
}

// ============================================================================
// Flat Fast Path Tests
// ============================================================================

// flattenJSONViaTree is the reference implementation behind the flat fast
// path's parity tests and A/B benchmarks: the decoded-interface{} tree walk
// FlattenJSON ran before the fast path existed. It reproduces the entry
// point's full pipeline — MaxEntries normalization, nodeCount result-map
// pre-sizing and the root-scalar gate — so results and errors are directly
// comparable on both sides.
func flattenJSONViaTree(tb testing.TB, data []byte, cfg JSONFlattenConfig) (map[string]string, error) {
	tb.Helper()
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = HardMaxVariables
	}
	_, _, nodeCount, _ := scanJSONLimits(data, 0, cfg.MaxDepth, HardMaxJSONNodes)
	var raw interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, &JSONError{Message: "invalid JSON syntax", Err: err}
	}
	// Mirror FlattenJSON's root-scalar gate so the fast-vs-tree parity test
	// compares the actual pipeline stages (the gate lives between decode and
	// walk in the real entry point).
	switch raw.(type) {
	case map[string]interface{}, []interface{}:
	default:
		return nil, &JSONError{
			Message: fmt.Sprintf("JSON document root must be an object or an array, not a scalar (%T)", raw),
		}
	}
	result := make(map[string]string, nodeCount/2)
	if err := flattenValue(raw, "", cfg, result, 0); err != nil {
		return nil, err
	}
	return result, nil
}

// TestFlattenJSON_FlatFastPathParity pins the flat fast path (scalar-leaf
// documents flattened straight from raw tokens) to byte-identical outcomes
// with the tree walk it shadows: values, keys, flag combinations, fallback
// shapes and error surfaces.
func TestFlattenJSON_FlatFastPathParity(t *testing.T) {
	truthy := defaultJSONCfg()
	falsy := defaultJSONCfg()
	falsy.NullAsEmpty = false
	falsy.NumberAsString = false
	falsy.BoolAsString = false

	inputs := []string{
		// Plain strings, escapes, unicode.
		`{"a":"plain","b":"with \"escape\"","c":"back\\slash","d":"new\nline","e":"é中"}`,
		// Numbers: integers, negatives, floats, exponents, large magnitudes.
		`{"i":42,"neg":-3,"f":1.0,"exp":1e21,"small":1e-7,"frac":0.1,"big":123456789012345678,"zero":0,"nzero":-0.0}`,
		// Bools and nulls.
		`{"t":true,"f":false,"n":null}`,
		// Strings alongside null: the string-only decode accepts null leaves
		// as zero values without an error, so this shape pins the
		// bytes.Contains(null) gate on that path.
		`{"a":"v","n":null}`,
		// Lowercase keys needing the uppercase fold.
		`{"var_0":"v0","VAR_1":"v1","Mixed_2":"v2"}`,
		// Whitespace-heavy layout.
		"{\n  \"a\" : \"v a\" ,\n\t\"b\": 2\n}",
		// Empty object.
		`{}`,
		// Duplicate keys (last wins under Inherit; FirstWins/Error rejected
		// by the pre-scan before either path runs).
		`{"a":"first","a":"second"}`,
	}

	for _, cfgName := range []string{"truthy", "falsy"} {
		cfg := truthy
		if cfgName == "falsy" {
			cfg = falsy
		}
		for _, input := range inputs {
			fast, errFast := FlattenJSON([]byte(input), cfg)
			tree, errTree := flattenJSONViaTree(t, []byte(input), cfg)
			if (errFast == nil) != (errTree == nil) {
				t.Fatalf("[%s] %s: error mismatch: fast=%v tree=%v", cfgName, input, errFast, errTree)
			}
			if errFast != nil {
				if errFast.Error() != errTree.Error() {
					t.Fatalf("[%s] %s: error text mismatch:\n fast=%q\n tree=%q", cfgName, input, errFast, errTree)
				}
				continue
			}
			if len(fast) != len(tree) {
				t.Fatalf("[%s] %s: len mismatch: fast=%d tree=%d", cfgName, input, len(fast), len(tree))
			}
			for k, v := range tree {
				got, ok := fast[k]
				if !ok {
					t.Fatalf("[%s] %s: key %q missing from fast result", cfgName, input, k)
				}
				if got != v {
					t.Fatalf("[%s] %s: key %q: fast=%q tree=%q", cfgName, input, k, got, v)
				}
			}
		}
	}
}

// TestFlattenJSON_FlatFastPathFallback pins the shapes the fast path must
// hand back to the tree path: nested containers, non-object roots, syntax
// errors, and the empty object key. Each asserts outcome parity with the
// tree walk rather than a literal expectation, so the fallback cannot drift.
func TestFlattenJSON_FlatFastPathFallback(t *testing.T) {
	inputs := []string{
		`{"group":{"host":"h","port":8000}}`, // nested object
		`{"list":[1,2,3]}`,                   // nested array
		`[1,2,3]`,                            // array root
		`42`,                                 // scalar root
		`null`,                               // null root
		`{"": "empty key"}`,                  // empty object key
		`{"a":1,}`,                           // syntax error
		`{"a":1}trailing`,                    // trailing data
		`{"a":1e999}`,                        // number out of float64 range
		`{"a":"bad \q escape"}`,              // invalid string escape
		`{"a": "   "}`,                       // whitespace-only value
		`{"a": "bad \u00zz escape"}`,         // malformed unicode escape
		`{"a": tru}`,                         // malformed boolean spelling
		`{"a": nul}`,                         // malformed null spelling
		`{"a_b":1,"A_B":2}`,                  // case-fold collision: tree walk raises the canonical error
	}
	for _, input := range inputs {
		fast, errFast := FlattenJSON([]byte(input), defaultJSONCfg())
		tree, errTree := flattenJSONViaTree(t, []byte(input), defaultJSONCfg())
		if (errFast == nil) != (errTree == nil) {
			t.Fatalf("%s: error mismatch: fast=%v tree=%v", input, errFast, errTree)
		}
		if errFast != nil {
			if errFast.Error() != errTree.Error() {
				t.Fatalf("%s: error text mismatch:\n fast=%q\n tree=%q", input, errFast, errTree)
			}
			continue
		}
		if len(fast) != len(tree) {
			t.Fatalf("%s: len mismatch: fast=%d tree=%d", input, len(fast), len(tree))
		}
		for k, v := range tree {
			if got := fast[k]; got != v {
				t.Fatalf("%s: key %q: fast=%q tree=%q", input, k, got, v)
			}
		}
	}
}

// TestFlattenJSON_FlatFastPathMaxEntries pins the in-flight entry bound on
// the fast path: a flat document with more leaves than the limit fails with
// the same canonical sentinel (errors.Is ErrMaxVariables) the tree walk
// raises, before any leaf is stored.
func TestFlattenJSON_FlatFastPathMaxEntries(t *testing.T) {
	cfg := defaultJSONCfg()
	cfg.MaxEntries = 3
	input := `{"a":1,"b":2,"c":3,"d":4}`
	_, err := FlattenJSON([]byte(input), cfg)
	if err == nil {
		t.Fatal("expected max-entries error")
	}
	if !errors.Is(err, ErrMaxVariables) {
		t.Fatalf("want ErrMaxVariables chain, got %v", err)
	}
	// Same error TYPE the tree walk raises for the same document; the
	// *ValidationError canonicalization belongs to the root parsers.
	var je *JSONError
	if !errors.As(err, &je) {
		t.Fatalf("want *JSONError, got %T: %v", err, err)
	}
}

// ============================================================================
// Flat Fast Path A/B Benchmarks (same binary, drift-free)
// ============================================================================

// benchmarkJSONFlatAB runs the fast path (FlattenJSON) and the tree
// reference alternately in ONE binary, so machine drift between runs
// cancels. b.Loop is not used because the tree variant needs the iteration
// guard differently; both sides report through b.ReportAllocs.
func benchmarkJSONFlatAB(b *testing.B, data []byte, cfg JSONFlattenConfig) {
	b.Run("fastpath", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := FlattenJSON(data, cfg); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("treepath", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := flattenJSONViaTree(b, data, cfg); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkJSONFlatAB_StringOnly measures the string-only flat document
// (the dominant config shape) on both paths.
func BenchmarkJSONFlatAB_StringOnly(b *testing.B) {
	benchmarkJSONFlatAB(b, []byte(`{"var_0":"value_0_with_some_content","var_1":"value_1_with_some_content","var_2":"value_2_with_some_content","var_3":"value_3_with_some_content","var_4":"value_4_with_some_content","var_5":"value_5_with_some_content","var_6":"value_6_with_some_content","var_7":"value_7_with_some_content","var_8":"value_8_with_some_content","var_9":"value_9_with_some_content"}`), defaultJSONCfg())
}

// BenchmarkJSONFlatAB_Mixed measures a flat document mixing strings,
// numbers, bools and null on both paths.
func BenchmarkJSONFlatAB_Mixed(b *testing.B) {
	benchmarkJSONFlatAB(b, []byte(`{"host":"db.example.com","port":5432,"timeout":30.5,"debug":true,"retry":false,"alias":null,"user":"admin","pool":10,"rate":0.25,"region":"us-east-1"}`), defaultJSONCfg())
}

// BenchmarkJSONFlatAB_Nested measures a nested document on both paths: the
// fast path must hand this back untouched (maxNesting gate), so the two
// sides should land within noise of each other.
func BenchmarkJSONFlatAB_Nested(b *testing.B) {
	benchmarkJSONFlatAB(b, []byte(`{"group_0":{"host":"host_0.example.com","port":8000,"enabled":true},"group_1":{"host":"host_1.example.com","port":8001,"enabled":true},"group_2":{"host":"host_2.example.com","port":8002,"enabled":true}}`), defaultJSONCfg())
}
