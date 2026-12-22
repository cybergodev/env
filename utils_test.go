package env

import (
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cybergodev/env/internal"
)

// ============================================================================
// parseBool Tests
// ============================================================================

func TestParseBool(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
		wantErr  bool
	}{
		{"", false, false},
		{"0", false, false},
		{"1", true, false},
		{"true", true, false},
		{"TRUE", true, false},
		{"false", false, false},
		{"FALSE", false, false},
		{"yes", true, false},
		{"Yes", true, false},
		{"YES", true, false},
		{"no", false, false},
		{"No", false, false},
		{"NO", false, false},
		{"on", true, false},
		{"On", true, false},
		{"ON", true, false},
		{"off", false, false},
		{"Off", false, false},
		{"OFF", false, false},
		{"enabled", true, false},
		{"Enabled", true, false},
		{"ENABLED", true, false},
		{"disabled", false, false},
		{"Disabled", false, false},
		{"DISABLED", false, false},
		{"y", false, true},
		{"Y", false, true},
		{"n", false, true},
		{"N", false, true},
		{"invalid", false, true},
		// Mixed case is the point of EqualFoldASCII's case folding.
		{"TrUe", true, false},
		{"yEs", true, false},
		// Leading/trailing whitespace around a valid token is trimmed first.
		{"  true  ", true, false},
		{"  ", false, false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result, err := parseBool(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseBool(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if result != tt.expected {
				t.Errorf("parseBool(%q) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// parseDuration Tests
// ============================================================================

func TestParseDuration(t *testing.T) {
	tests := []struct {
		input    string
		expected time.Duration
		wantErr  bool
	}{
		{"", 0, true},
		{"0", 0, false},
		{"30s", 30 * time.Second, false},
		{"5m", 5 * time.Minute, false},
		{"1h", time.Hour, false},
		{"1.5h", 90 * time.Minute, false},
		{"invalid", 0, true},
		{"  30s", 30 * time.Second, false},
		// Negative durations are valid time.ParseDuration input.
		{"-30s", -30 * time.Second, false},
		// Bare numbers lack a unit (only "0" is unit-less) and error out.
		{"3000", 0, true},
		// Whitespace-only input trims to "" which time.ParseDuration rejects.
		{"   ", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result, err := parseDuration(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseDuration(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if result != tt.expected {
				t.Errorf("parseDuration(%q) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// parseInt Tests
// ============================================================================

func TestParseInt(t *testing.T) {
	tests := []struct {
		input    string
		expected int64
		wantErr  bool
	}{
		{"", 0, true},
		{"0", 0, false},
		{"42", 42, false},
		{"-42", -42, false},
		{"123", 123, false},
		{"invalid", 0, true},
		{"  42", 42, false},
		// int64 overflow: MaxInt64 + 1.
		{"9223372036854775808", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result, err := parseInt(tt.input, 64)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseInt(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if result != tt.expected {
				t.Errorf("parseInt(%q) = %d, want %d", tt.input, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// parseUint Tests
// ============================================================================

func TestParseUint(t *testing.T) {
	tests := []struct {
		input    string
		expected uint64
		wantErr  bool
	}{
		// Empty errors here (unlike parseBool, which returns false for "").
		{"", 0, true},
		{"0", 0, false},
		{"42", 42, false},
		{"18446744073709551615", 18446744073709551615, false}, // uint64 max
		{"-1", 0, true},  // negatives are invalid unsigned input
		{"1.5", 0, true}, // not base-10 integer syntax
		{"invalid", 0, true},
		{"18446744073709551616", 0, true}, // 2^64: one past uint64 max
		{"  42", 42, false},               // trimmed before parsing
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result, err := parseUint(tt.input, 64)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseUint(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if result != tt.expected {
				t.Errorf("parseUint(%q) = %d, want %d", tt.input, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// parseFloat64 Tests
// ============================================================================

func TestParseFloat64(t *testing.T) {
	tests := []struct {
		input    string
		expected float64
		wantErr  bool
	}{
		{"", 0, true},
		{"3.14", 3.14, false},
		{"-2.5", -2.5, false},
		{"42", 42, false}, // bare integer parses fine
		// Pinned: "1e999" overflows float64, and strconv.ParseFloat reports
		// ErrRange (returning ±Inf alongside the error) — parseFloat64
		// surfaces that as a *ValidationError, not as ±Inf.
		{"1e999", 0, true},
		{"invalid", 0, true},
		{"  3.5", 3.5, false}, // trimmed before parsing
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result, err := parseFloat64(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseFloat64(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if result != tt.expected {
				t.Errorf("parseFloat64(%q) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// Marshal With Format Tests
// ============================================================================

// TestMarshalWithFormat is the single table covering format selection
// (dotenv/json/yaml), map and struct inputs, always-sorted key output, and
// unsupported input errors. Marshal defaults to FormatEnv, so one explicit
// FormatEnv row covers both the no-argument and the explicit call path.
//
// When sortedKeys is non-empty, each key must occur at a strictly increasing
// index — a real ordering assertion per format. JSON and YAML both nest
// underscore keys one level ("A_KEY" -> {"A": {"KEY": ...}} / "A:\n  KEY:"),
// so their sortedKeys are the top-level container keys, emitted in sorted
// order.
func TestMarshalWithFormat(t *testing.T) {
	type utAppConfig struct {
		Name string `env:"APP_NAME"`
		Port int    `env:"APP_PORT"`
	}

	mapInput := map[string]string{
		"APP_NAME": "myapp",
		"APP_PORT": "8080",
		"DEBUG":    "true",
	}
	structInput := utAppConfig{Name: "myapp", Port: 8080}
	sortedInput := map[string]string{
		"Z_KEY": "z",
		"A_KEY": "a",
		"M_KEY": "m",
	}

	tests := []struct {
		name        string
		input       any
		format      FileFormat
		wantSubstrs []string
		sortedKeys  []string // must occur at strictly increasing indexes
		wantErr     bool
	}{
		{
			name:        "map to dotenv",
			input:       mapInput,
			format:      FormatEnv,
			wantSubstrs: []string{"APP_NAME=myapp"},
		},
		{
			name:        "map to json nests underscore keys",
			input:       mapInput,
			format:      FormatJSON,
			wantSubstrs: []string{`"APP"`, `"NAME"`},
		},
		{
			name:        "map to yaml nests underscore keys",
			input:       mapInput,
			format:      FormatYAML,
			wantSubstrs: []string{"APP:\n  NAME: myapp"},
		},
		{
			name:        "struct to dotenv",
			input:       structInput,
			format:      FormatEnv,
			wantSubstrs: []string{"APP_NAME=myapp", "APP_PORT=8080"},
		},
		{
			name:        "struct to json",
			input:       structInput,
			format:      FormatJSON,
			wantSubstrs: []string{`"NAME"`, `"myapp"`},
		},
		{
			name:        "struct to yaml nests underscore keys",
			input:       structInput,
			format:      FormatYAML,
			wantSubstrs: []string{"APP:\n  NAME: myapp"},
		},
		{
			name:        "struct pointer to dotenv",
			input:       &structInput,
			format:      FormatEnv,
			wantSubstrs: []string{"APP_NAME=myapp"},
		},
		{
			name:       "dotenv keys are sorted",
			input:      sortedInput,
			format:     FormatEnv,
			sortedKeys: []string{"A_KEY", "M_KEY", "Z_KEY"},
		},
		{
			name:       "json keys are sorted",
			input:      sortedInput,
			format:     FormatJSON,
			sortedKeys: []string{`"A"`, `"M"`, `"Z"`},
		},
		{
			name:       "yaml keys are sorted",
			input:      sortedInput,
			format:     FormatYAML,
			sortedKeys: []string{"A:\n", "M:\n", "Z:\n"},
		},
		{
			name:    "nil input errors",
			input:   nil,
			format:  FormatEnv,
			wantErr: true,
		},
		{
			// toMap falls through to MarshalStruct, which rejects non-struct
			// kinds ("expected struct or pointer to struct").
			name:    "int input errors",
			input:   42,
			format:  FormatEnv,
			wantErr: true,
		},
		{
			name:    "slice input errors",
			input:   []int{1},
			format:  FormatEnv,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Marshal(tt.input, tt.format)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Marshal() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			for _, sub := range tt.wantSubstrs {
				if !strings.Contains(result, sub) {
					t.Errorf("Marshal() output missing %q, got:\n%s", sub, result)
				}
			}
			prevIdx := -1
			for _, key := range tt.sortedKeys {
				idx := strings.Index(result, key)
				if idx < 0 {
					t.Errorf("Marshal() output missing sorted key %q, got:\n%s", key, result)
					return
				}
				if idx <= prevIdx {
					t.Errorf("Marshal() sorted key %q at index %d must come after the previous key at index %d, got:\n%s", key, idx, prevIdx, result)
					return
				}
				prevIdx = idx
			}
		})
	}
}

// ============================================================================
// IsMarshalError Tests
// ============================================================================

func TestIsMarshalError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "is marshal error",
			err:      &MarshalError{Field: "test", Message: "test"},
			expected: true,
		},
		{
			name:     "is validation error",
			err:      &ValidationError{Field: "test", Message: "test"},
			expected: false,
		},
		{
			name:     "is other error",
			err:      errors.New("test"),
			expected: false,
		},
		{
			name:     "is nil",
			err:      nil,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := IsMarshalError(tt.err)
			if result != tt.expected {
				t.Errorf("IsMarshalError() = %v, want %v", result, tt.expected)
			}
		})
	}
}

// ============================================================================
// MarshalStruct Tests
// ============================================================================

// testMarshaler implements the Marshaler interface for testing.
type testMarshaler struct {
	data string
}

func (m *testMarshaler) MarshalEnv() ([]byte, error) {
	return []byte(m.data), nil
}

func TestToMap(t *testing.T) {
	tests := []struct {
		name    string
		input   interface{}
		want    map[string]string
		wantErr bool
	}{
		{
			name:  "map[string]string passthrough",
			input: map[string]string{"KEY": "value"},
			want:  map[string]string{"KEY": "value"},
		},
		{
			name:    "nil input",
			input:   nil,
			wantErr: true,
		},
		{
			name:    "nil map pointer",
			input:   (*map[string]string)(nil),
			wantErr: true,
		},
		{
			name: "valid map pointer",
			input: func() interface{} {
				m := map[string]string{"KEY": "value"}
				return &m
			}(),
			want: map[string]string{"KEY": "value"},
		},
		{
			name: "struct input",
			input: struct {
				Name string `env:"NAME"`
			}{Name: "test"},
			want: map[string]string{"NAME": "test"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := toMap(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("toMap() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				for k, v := range tt.want {
					if got[k] != v {
						t.Errorf("toMap()[%q] = %q, want %q", k, got[k], v)
					}
				}
			}
		})
	}
}

// TestMarshalStruct covers the struct-to-map direction: the Marshaler
// interface branch (the whole value renders through MarshalEnv), a tagged
// basic struct, and the empty struct.
func TestMarshalStruct(t *testing.T) {
	type TestMarshalConfig struct {
		Name string `env:"NAME"`
		Port int    `env:"PORT"`
	}

	tests := []struct {
		name     string
		marshal  func() (map[string]string, error)
		wantKeys map[string]string // exact key expectations; nil for the empty row
		wantLen  int
	}{
		{
			name: "implements Marshaler interface",
			marshal: func() (map[string]string, error) {
				return MarshalStruct(&testMarshaler{data: "KEY=value\nPORT=8080"})
			},
			wantKeys: map[string]string{"KEY": "value", "PORT": "8080"},
			wantLen:  2,
		},
		{
			name: "basic struct",
			marshal: func() (map[string]string, error) {
				return MarshalStruct(&TestMarshalConfig{Name: "test", Port: 8080})
			},
			wantKeys: map[string]string{"NAME": "test", "PORT": "8080"},
			wantLen:  2,
		},
		{
			name: "empty struct",
			marshal: func() (map[string]string, error) {
				return MarshalStruct(&struct{}{})
			},
			wantKeys: nil,
			wantLen:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.marshal()
			if err != nil {
				t.Fatalf("MarshalStruct() error = %v", err)
			}
			if len(result) != tt.wantLen {
				t.Fatalf("len(result) = %d, want %d (%v)", len(result), tt.wantLen, result)
			}
			for k, want := range tt.wantKeys {
				if result[k] != want {
					t.Errorf("result[%q] = %q, want %q", k, result[k], want)
				}
			}
		})
	}
}

// ============================================================================
// UnmarshalInto Tests
// ============================================================================

func TestUnmarshalInto(t *testing.T) {
	t.Run("basic struct", func(t *testing.T) {
		type TestUnmarshalConfig struct {
			Name string `env:"NAME"`
			Port int    `env:"PORT"`
		}

		data := map[string]string{
			"NAME": "test",
			"PORT": "8080",
		}

		var c TestUnmarshalConfig
		err := UnmarshalInto(data, &c)
		if err != nil {
			t.Fatalf("UnmarshalInto() error = %v", err)
		}
		if c.Name != "test" {
			t.Errorf("c.Name = %q, want %q", c.Name, "test")
		}
		if c.Port != 8080 {
			t.Errorf("c.Port = %d, want %d", c.Port, 8080)
		}
	})

	t.Run("pointer to nil pointer", func(t *testing.T) {
		// Both a nil map and a populated map hit the same guard in
		// UnmarshalInto: the destination's element is a nil pointer, not a
		// struct ("expected pointer to struct").
		type TestUnmarshalConfigNil struct {
			Name string `env:"NAME"`
		}
		for _, data := range []map[string]string{nil, {"NAME": "test"}} {
			var c *TestUnmarshalConfigNil
			err := UnmarshalInto(data, &c)
			if err == nil {
				t.Error("UnmarshalInto() should return error for pointer to nil pointer")
			}
		}
	})

	t.Run("nil map into valid struct pointer", func(t *testing.T) {
		// Pinned: a nil map is NOT an error — every field lookup misses and
		// the struct keeps its zero value (UnmarshalInto → StructInto).
		type TestUnmarshalConfigEmptyMap struct {
			Name string `env:"NAME"`
		}
		var c TestUnmarshalConfigEmptyMap
		err := UnmarshalInto(nil, &c)
		if err != nil {
			t.Errorf("UnmarshalInto(nil, &c) error = %v, want nil", err)
		}
		if c.Name != "" {
			t.Errorf("c.Name = %q, want zero value", c.Name)
		}
	})

	t.Run("non-pointer", func(t *testing.T) {
		data := map[string]string{
			"NAME": "test",
		}
		var c int
		err := UnmarshalInto(data, c)
		if err == nil {
			t.Error("UnmarshalInto() should return error for non-pointer")
		}
	})

	t.Run("non-struct pointer", func(t *testing.T) {
		data := map[string]string{}
		var c string
		err := UnmarshalInto(data, &c)
		if err == nil {
			t.Error("UnmarshalInto() should return error for pointer to non-struct")
		}
	})

	t.Run("narrow integer field rejects out-of-range value", func(t *testing.T) {
		// Regression: values were parsed at 64-bit width and then silently
		// truncated by reflect (300 → 44 in an int8 field). They must error.
		type NarrowConfig struct {
			Port int8 `env:"PORT"`
		}
		var c NarrowConfig
		err := UnmarshalInto(map[string]string{"PORT": "300"}, &c)
		if err == nil {
			t.Fatalf("UnmarshalInto() succeeded with out-of-range int8 value, Port = %d", c.Port)
		}
		if c.Port != 0 {
			t.Errorf("Port = %d on failure, want untouched zero value", c.Port)
		}
	})
}

// TestMarshalYAMLRoundTripFidelity verifies that string values which look like
// YAML scalars (bools, null, numbers) and values with trailing whitespace
// survive a Marshal→UnmarshalMap round trip through FormatYAML unchanged.
// Regression: they were emitted unquoted, so the YAML reader coerced them
// ("null" → "", "true" → "true"/bool normalization, trailing space stripped).
func TestMarshalYAMLRoundTripFidelity(t *testing.T) {
	original := map[string]string{
		"MODE":       "null",
		"EMPTY_WORD": "~",
		"FLAG":       "true",
		"OTHER_FLAG": "false",
		"NUMBER":     "8080",
		"RATIO":      "3.14",
		"SPACED":     "trailing ",
	}
	data, err := Marshal(original, FormatYAML)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	roundTripped, err := UnmarshalMap(data, FormatYAML)
	if err != nil {
		t.Fatalf("UnmarshalMap() error = %v", err)
	}

	for key, want := range original {
		if got := roundTripped[key]; got != want {
			t.Errorf("round trip changed %s: got %q, want %q (marshaled as:\n%s)", key, got, want, data)
		}
	}
}

// ============================================================================
// UnmarshalStruct (String Version) Tests
// ============================================================================
func TestUnmarshalStructFromString(t *testing.T) {
	// One shared destination type: SERVER_HOST/SERVER_PORT match the
	// flattened keys of the nested JSON/YAML documents below.
	type utServerConfig struct {
		Host string `env:"SERVER_HOST"`
		Port int    `env:"SERVER_PORT"`
	}

	tests := []struct {
		name     string
		data     string
		format   FileFormat
		wantHost string
		wantPort int
	}{
		{
			name:     "env format to struct",
			data:     "SERVER_HOST=localhost\nSERVER_PORT=8080",
			format:   FormatEnv,
			wantHost: "localhost",
			wantPort: 8080,
		},
		{
			name:     "json format to struct",
			data:     `{"server": {"host": "localhost", "port": 8080}}`,
			format:   FormatJSON,
			wantHost: "localhost",
			wantPort: 8080,
		},
		{
			name:     "yaml format to struct",
			data:     "server:\n  host: localhost\n  port: 8080\n",
			format:   FormatYAML,
			wantHost: "localhost",
			wantPort: 8080,
		},
		{
			// Port absent from the data stays at its zero value.
			name:     "auto-detect json",
			data:     `{"server": {"host": "auto-detected"}}`,
			format:   FormatAuto,
			wantHost: "auto-detected",
			wantPort: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg utServerConfig
			if err := UnmarshalStruct(tt.data, &cfg, tt.format); err != nil {
				t.Fatalf("UnmarshalStruct() error = %v", err)
			}
			if cfg.Host != tt.wantHost {
				t.Errorf("cfg.Host = %q, want %q", cfg.Host, tt.wantHost)
			}
			if cfg.Port != tt.wantPort {
				t.Errorf("cfg.Port = %d, want %d", cfg.Port, tt.wantPort)
			}
		})
	}
}

// ============================================================================
// UnmarshalMap Tests
// ============================================================================

func TestUnmarshalMap(t *testing.T) {
	// deepYAML nests two levels beyond defaultStructuredMaxDepth so the
	// flatten step must reject it regardless of the default's exact value.
	var deepYAML strings.Builder
	for i := range defaultStructuredMaxDepth + 2 {
		deepYAML.WriteString(strings.Repeat("  ", i))
		deepYAML.WriteString("key:\n")
	}
	deepYAML.WriteString(strings.Repeat("  ", defaultStructuredMaxDepth+2))
	deepYAML.WriteString("leaf: deep")

	// deepJSON is the JSON counterpart: each '{"a":' opens one bracket, so
	// the nesting exceeds defaultStructuredMaxDepth by two.
	var deepJSON strings.Builder
	deepJSON.WriteString(strings.Repeat(`{"a":`, defaultStructuredMaxDepth+2))
	deepJSON.WriteString("1")
	deepJSON.WriteString(strings.Repeat("}", defaultStructuredMaxDepth+2))

	tests := []struct {
		name    string
		data    string
		formats []FileFormat
		want    map[string]string
		wantLen int // expected len(result); defaults to len(want)
		wantErr bool
	}{
		{
			name: "env format (default)",
			data: "KEY=value\nPORT=8080",
			want: map[string]string{"KEY": "value", "PORT": "8080"},
		},
		{
			name:    "empty env input yields empty map",
			data:    "",
			wantLen: 0,
		},
		{
			name:    "json format",
			data:    `{"database": {"host": "localhost", "port": 5432}}`,
			formats: []FileFormat{FormatJSON},
			want:    map[string]string{"DATABASE_HOST": "localhost", "DATABASE_PORT": "5432"},
		},
		{
			// Boundary: empty JSON input short-circuits to an empty map.
			name:    "empty json input yields empty map",
			data:    "",
			formats: []FileFormat{FormatJSON},
			wantLen: 0,
		},
		{
			name:    "invalid json returns error",
			data:    `{invalid json}`,
			formats: []FileFormat{FormatJSON},
			wantErr: true,
		},
		{
			name:    "yaml format",
			data:    "database:\n  host: localhost\n  port: 5432\n",
			formats: []FileFormat{FormatYAML},
			want:    map[string]string{"DATABASE_HOST": "localhost", "DATABASE_PORT": "5432"},
		},
		{
			// Boundary: empty YAML input short-circuits to an empty map.
			name:    "empty yaml input yields empty map",
			data:    "",
			formats: []FileFormat{FormatYAML},
			wantLen: 0,
		},
		{
			// Boundary: nesting beyond the default structured depth errors.
			name:    "yaml exceeding depth limit returns error",
			data:    deepYAML.String(),
			formats: []FileFormat{FormatYAML},
			wantErr: true,
		},
		{
			// Boundary: the JSON counterpart of the YAML depth row above.
			name:    "json exceeding depth limit returns error",
			data:    deepJSON.String(),
			formats: []FileFormat{FormatJSON},
			wantErr: true,
		},
		{
			// Pinned: a top-level JSON array flattens to bare indexed keys —
			// the underscore array-index join applied to an empty prefix.
			name:    "top-level json array flattens to indexed keys",
			data:    `[1, 2, 3]`,
			formats: []FileFormat{FormatJSON},
			want:    map[string]string{"_0": "1", "_1": "2", "_2": "3"},
		},
		{
			name:    "auto-detect json",
			data:    `{"key": "value"}`,
			formats: []FileFormat{FormatAuto},
			want:    map[string]string{"KEY": "value"},
		},
		{
			name:    "auto-detect yaml",
			data:    "key: value\nother: test",
			formats: []FileFormat{FormatAuto},
			want:    map[string]string{"KEY": "value", "OTHER": "test"},
		},
		{
			name:    "auto-detect env (default)",
			data:    "KEY=value\nOTHER=test",
			formats: []FileFormat{FormatAuto},
			want:    map[string]string{"KEY": "value", "OTHER": "test"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := UnmarshalMap(tt.data, tt.formats...)
			if (err != nil) != tt.wantErr {
				t.Fatalf("UnmarshalMap() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			for key, want := range tt.want {
				if result[key] != want {
					t.Errorf("result[%q] = %q, want %q", key, result[key], want)
				}
			}
			// wantLen defaults to len(want) so a row listing expected keys
			// also pins the result size.
			wantLen := tt.wantLen
			if wantLen == 0 {
				wantLen = len(tt.want)
			}
			if len(result) != wantLen {
				t.Errorf("len(result) = %d, want %d (got %v)", len(result), wantLen, result)
			}
		})
	}
}

// ============================================================================
// detectDataFormat Tests
// ============================================================================

func TestDetectDataFormat(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected FileFormat
	}{
		{"json object", `{"key": "value"}`, FormatJSON},
		{"json array", `[1, 2, 3]`, FormatJSON},
		// A '{' prefix decides JSON before any validity check.
		{"json prefix decides regardless of validity", "{invalid", FormatJSON},
		{"yaml with colon", "key: value", FormatYAML},
		{"yaml with list", "- item1\n- item2", FormatYAML},
		// A colon without a trailing space is not the YAML "key: value" pattern.
		{"colon without space is env", "key:value", FormatEnv},
		// A dash without a trailing space is not a YAML list item.
		{"dash without space is env", "-item", FormatEnv},
		{"env format", "KEY=value", FormatEnv},
		// Detection stops at the first valid line: an env line first means
		// later YAML lines never influence the result.
		{"env first line wins over later yaml", "KEY=value\nhost: localhost", FormatEnv},
		{"env with comment", "# comment\nKEY=value", FormatEnv},
		{"empty string", "", FormatEnv},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := detectDataFormat(tt.input)
			if result != tt.expected {
				t.Errorf("detectDataFormat(%q) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

// ============================================================================
// Mock Validators for Testing (from adapters_test.go)
// ============================================================================

// mockLineKeyValidator only implements ValidateKey (KeyValidator).
// Used for testing the validatorInterfaceWrapper with minimal interface.
type mockLineKeyValidator struct {
	err error
}

func (m *mockLineKeyValidator) ValidateKey(key string) error {
	return m.err
}

// mockLineKeyValueValidator implements ValidateKey and ValidateValue but not ValidateRequired.
type mockLineKeyValueValidator struct {
	keyErr   error
	valueErr error
}

func (v *mockLineKeyValueValidator) ValidateKey(key string) error {
	return v.keyErr
}

func (v *mockLineKeyValueValidator) ValidateValue(value string) error {
	return v.valueErr
}

// fullMockValidator implements the complete Validator interface.
type fullMockValidator struct {
	keyErr      error
	valueErr    error
	requiredErr error
}

func (f *fullMockValidator) ValidateKey(key string) error {
	return f.keyErr
}

func (f *fullMockValidator) ValidateValue(value string) error {
	return f.valueErr
}

func (f *fullMockValidator) ValidateRequired(keys map[string]bool) error {
	return f.requiredErr
}

// minimalMockValidator implements Validator but ValidateRequired returns ErrValidateRequiredUnsupported.
type minimalMockValidator struct {
	keyErr   error
	valueErr error
}

func (m *minimalMockValidator) ValidateKey(key string) error {
	return m.keyErr
}

func (m *minimalMockValidator) ValidateValue(value string) error {
	return m.valueErr
}

func (m *minimalMockValidator) ValidateRequired(keys map[string]bool) error {
	return ErrValidateRequiredUnsupported
}

// ============================================================================
// validatorInterfaceWrapper Tests
// ============================================================================

// TestValidatorInterfaceWrapper pins the minimal-validator adapter's three
// method behaviors in one table: ValidateKey delegates (both outcomes),
// ValidateValue delegates only when the wrapped validator implements
// ValueValidator, and ValidateRequired reports the documented
// ErrValidateRequiredUnsupported for a capability-less validator.
func TestValidatorInterfaceWrapper(t *testing.T) {
	t.Run("ValidateKey passes and fails", func(t *testing.T) {
		tests := []struct {
			name    string
			wrapper *validatorInterfaceWrapper
			key     string
			wantErr bool
		}{
			{
				name:    "passes validation",
				wrapper: &validatorInterfaceWrapper{&mockLineKeyValidator{}},
				key:     "TEST_KEY",
				wantErr: false,
			},
			{
				name:    "fails validation",
				wrapper: &validatorInterfaceWrapper{&mockLineKeyValidator{err: errors.New("invalid key")}},
				key:     "BAD_KEY",
				wantErr: true,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := tt.wrapper.ValidateKey(tt.key)
				if (err != nil) != tt.wantErr {
					t.Errorf("ValidateKey() error = %v, wantErr %v", err, tt.wantErr)
				}
			})
		}
	})

	t.Run("ValidateValue delegates when supported", func(t *testing.T) {
		// mockLineKeyValueValidator implements both KeyValidator and ValueValidator
		val := &mockLineKeyValueValidator{valueErr: errors.New("bad value")}
		wrapper := &validatorInterfaceWrapper{val}

		err := wrapper.ValidateValue("bad")
		if err == nil {
			t.Error("ValidateValue() should delegate to LineValueValidator")
		}
		if err.Error() != "bad value" {
			t.Errorf("ValidateValue() error = %v, want 'bad value'", err)
		}
	})

	t.Run("ValidateValue returns nil when unsupported", func(t *testing.T) {
		wrapper := &validatorInterfaceWrapper{&mockLineKeyValidator{}}
		err := wrapper.ValidateValue("any value")
		if err != nil {
			t.Errorf("ValidateValue() should return nil when LineValueValidator not implemented, got %v", err)
		}
	})

	t.Run("ValidateRequired returns ErrValidateRequiredUnsupported", func(t *testing.T) {
		wrapper := &validatorInterfaceWrapper{&mockLineKeyValidator{}}
		keys := map[string]bool{"KEY1": true, "KEY2": true}

		err := wrapper.ValidateRequired(keys)
		if !errors.Is(err, ErrValidateRequiredUnsupported) {
			t.Errorf("ValidateRequired() error = %v, want ErrValidateRequiredUnsupported", err)
		}
	})
}

// ============================================================================
// Integration Tests with ComponentFactory
// ============================================================================

// TestComponentFactory_Validator covers the three validator wirings in one
// table: a minimal custom validator (ValidateRequired unsupported), a full
// custom validator (delegates), and the built-in validator with required
// keys (reports the missing key itself).
func TestComponentFactory_Validator(t *testing.T) {
	tests := []struct {
		name            string
		cfgFn           func() Config
		wantUnsupported bool   // ValidateRequired returns ErrValidateRequiredUnsupported
		wantRequiredMsg string // non-empty: exact error message; empty: any non-nil error
	}{
		{
			name: "minimal custom validator",
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.CustomValidator = &minimalMockValidator{}
				return cfg
			},
			wantUnsupported: true,
		},
		{
			name: "full custom validator",
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.CustomValidator = &fullMockValidator{requiredErr: errors.New("missing keys")}
				return cfg
			},
			wantRequiredMsg: "missing keys",
		},
		{
			name: "built-in validator with required keys",
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.RequiredKeys = []string{"REQUIRED_KEY"}
				return cfg
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfgFn()
			factory := cfg.buildComponentFactory()
			defer func() { _ = factory.Close() }() // best-effort cleanup

			validator := factory.Validator()

			// ValidateKey passes under every wiring.
			if err := validator.ValidateKey("TEST_KEY"); err != nil {
				t.Errorf("ValidateKey() error = %v, want nil", err)
			}

			err := validator.ValidateRequired(map[string]bool{"OTHER_KEY": true})
			if got := errors.Is(err, ErrValidateRequiredUnsupported); got != tt.wantUnsupported {
				t.Errorf("ValidateRequired() = %v, ErrValidateRequiredUnsupported match = %v, want %v", err, got, tt.wantUnsupported)
			}
			switch {
			case tt.wantUnsupported:
				if err == nil {
					t.Error("ValidateRequired() should return an error")
				}
			case tt.wantRequiredMsg != "":
				if err == nil || err.Error() != tt.wantRequiredMsg {
					t.Errorf("ValidateRequired() = %v, want error %q", err, tt.wantRequiredMsg)
				}
			default:
				if err == nil {
					t.Error("ValidateRequired() should fail for missing required key")
				}
			}
		})
	}
}

// ============================================================================
// Integration Tests with Loader
// ============================================================================

// TestLoader_CustomValidatorRequiredCapability pins the minimal-validator
// capability contract end to end: a validator without HasRequiredKeys support
// surfaces ErrValidateRequiredUnsupported wherever RequiredKeys must be
// checked (during New with files, or later via Validate), while a full
// validator never returns the unsupported sentinel.
func TestLoader_CustomValidatorRequiredCapability(t *testing.T) {
	tests := []struct {
		name string
		// validator is installed as cfg.CustomValidator.
		validator Validator
		// filenames controls whether New() parses files (required-check
		// fires during New) or nothing (it fires during Validate).
		filenames []string
		// wantNewErr is the sentinel New() must match; nil means New must
		// succeed and the assertion moves to Validate().
		wantNewErr error
		// wantValidateUnsupported: after a successful New, Validate() must
		// (true) or must not (false) match ErrValidateRequiredUnsupported.
		wantValidateUnsupported bool
	}{
		{
			name:                    "minimal validator fails New when required keys must be checked",
			validator:               &minimalMockValidator{},
			filenames:               []string{"test.env"},
			wantNewErr:              ErrValidateRequiredUnsupported,
			wantValidateUnsupported: true,
		},
		{
			name:                    "minimal validator defers unsupported error to Validate without files",
			validator:               &minimalMockValidator{},
			filenames:               []string{},
			wantValidateUnsupported: true,
		},
		{
			name:                    "full validator never reports the unsupported sentinel",
			validator:               &fullMockValidator{},
			filenames:               []string{"test.env"},
			wantValidateUnsupported: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := newTestFileSystem()
			fs.files["test.env"] = "EXISTING_KEY=value"

			cfg := DefaultConfig()
			cfg.FileSystem = fs
			cfg.Filenames = tt.filenames
			cfg.RequiredKeys = []string{"REQUIRED_KEY"}
			cfg.CustomValidator = tt.validator

			loader, err := New(cfg)
			if tt.wantNewErr != nil {
				if !errors.Is(err, tt.wantNewErr) {
					t.Errorf("New() error = %v, want errors.Is(err, %v)", err, tt.wantNewErr)
				}
				if err == nil {
					_ = loader.Close() // best-effort cleanup
				}
				return
			}
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			defer func() { _ = loader.Close() }() // best-effort cleanup

			err = loader.Validate()
			if got := errors.Is(err, ErrValidateRequiredUnsupported); got != tt.wantValidateUnsupported {
				t.Errorf("Validate() = %v, want errors.Is(err, ErrValidateRequiredUnsupported) = %v", err, tt.wantValidateUnsupported)
			}
		})
	}
}

// ============================================================================
// ErrValidateRequiredUnsupported Tests
// ============================================================================

func TestErrValidateRequiredUnsupported(t *testing.T) {
	errMsg := ErrValidateRequiredUnsupported.Error()
	if !strings.Contains(errMsg, "ValidateRequired") {
		t.Errorf("Error message should mention ValidateRequired, got: %s", errMsg)
	}
	if !strings.Contains(errMsg, "Validator") {
		t.Errorf("Error message should mention Validator interface, got: %s", errMsg)
	}
}

// ============================================================================
// Auditor Tests (the built-in *internal.Auditor is exposed directly as
// FullAuditLogger — no adapter wrapper)
// ============================================================================

// utRecordingAuditHandler is an AuditHandler that records every event it
// receives. The mutex guards the slice because audit calls arrive from
// loader paths that may run concurrently.
type utRecordingAuditHandler struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (h *utRecordingAuditHandler) Log(event AuditEvent) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, event)
	return nil
}

func (h *utRecordingAuditHandler) Close() error {
	return nil
}

// recorded returns a snapshot of the events received so far.
func (h *utRecordingAuditHandler) recorded() []AuditEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]AuditEvent(nil), h.events...)
}

func TestAuditor_IntegrationWithLoader(t *testing.T) {
	fs := newTestFileSystem()
	fs.files[".env"] = "KEY=value"

	handler := &utRecordingAuditHandler{}

	cfg := DefaultConfig()
	cfg.FileSystem = fs
	cfg.AuditEnabled = true
	cfg.AuditHandler = handler

	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = loader.Close() }() // best-effort cleanup

	if loader.GetString("KEY") != "value" {
		t.Errorf("GetString(\"KEY\") = %q, want %q", loader.GetString("KEY"), "value")
	}

	// Audit must actually flow through the custom handler: loading .env
	// emits at least one "load" action event (the "loaded files" summary).
	var actions []AuditAction
	loadSeen := false
	for _, ev := range handler.recorded() {
		actions = append(actions, ev.Action)
		if ev.Action == ActionLoad {
			loadSeen = true
		}
	}
	if len(actions) == 0 {
		t.Fatal("expected at least one audit event, got none")
	}
	if !loadSeen {
		t.Errorf("expected an audit event with action %q, got actions %v", ActionLoad, actions)
	}
}

// ============================================================================
// auditorInterfaceWrapper Tests
// ============================================================================

type mockAuditLogger struct {
	lastAction AuditAction
	lastKey    string
	lastErrMsg string
	logError   error
}

func (m *mockAuditLogger) LogError(action AuditAction, key, errMsg string) error {
	m.lastAction = action
	m.lastKey = key
	m.lastErrMsg = errMsg
	return m.logError
}

type mockFullAuditLogger struct {
	logs []string
}

func (m *mockFullAuditLogger) Log(action AuditAction, key, reason string, success bool) error {
	m.logs = append(m.logs, "Log")
	return nil
}

func (m *mockFullAuditLogger) LogError(action AuditAction, key, errMsg string) error {
	m.logs = append(m.logs, "LogError")
	return nil
}

func (m *mockFullAuditLogger) LogWithFile(action AuditAction, key, file, reason string, success bool) error {
	m.logs = append(m.logs, "LogWithFile")
	return nil
}

func (m *mockFullAuditLogger) LogWithDuration(action AuditAction, key, reason string, success bool, duration time.Duration) error {
	m.logs = append(m.logs, "LogWithDuration")
	return nil
}

func (m *mockFullAuditLogger) Close() error {
	m.logs = append(m.logs, "Close")
	return nil
}

func TestAuditorInterfaceWrapper(t *testing.T) {
	tests := []struct {
		name      string
		invoke    func(w *auditorInterfaceWrapper) error
		wantMsg   string // expected mockAuditLogger.lastErrMsg ("": assert non-empty)
		wantMsgOK bool   // true: assert non-empty instead of exact match
	}{
		{
			name: "Log success",
			invoke: func(w *auditorInterfaceWrapper) error {
				return w.Log(ActionSet, "KEY", "reason", true)
			},
			wantMsg: "[ok] reason",
		},
		{
			name: "Log failure",
			invoke: func(w *auditorInterfaceWrapper) error {
				return w.Log(ActionSet, "KEY", "reason", false)
			},
			wantMsg: "[error] reason",
		},
		{
			name: "LogWithFile",
			invoke: func(w *auditorInterfaceWrapper) error {
				return w.LogWithFile(ActionSet, "KEY", "test.env", "reason", true)
			},
			wantMsg: "[ok] reason (file: test.env)",
		},
		{
			name: "LogWithDuration",
			invoke: func(w *auditorInterfaceWrapper) error {
				return w.LogWithDuration(ActionSet, "KEY", "reason", true, 100*time.Millisecond)
			},
			wantMsgOK: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockAuditLogger{}
			wrapper := &auditorInterfaceWrapper{AuditLogger: mock}

			if err := tt.invoke(wrapper); err != nil {
				t.Fatalf("invoke() error = %v", err)
			}
			switch {
			case tt.wantMsgOK:
				if mock.lastErrMsg == "" {
					t.Error("should produce non-empty message")
				}
			case mock.lastErrMsg != tt.wantMsg:
				t.Errorf("errMsg = %q, want %q", mock.lastErrMsg, tt.wantMsg)
			}
		})
	}

	t.Run("Close non-closer returns nil", func(t *testing.T) {
		wrapper := &auditorInterfaceWrapper{AuditLogger: &mockAuditLogger{}}
		if err := wrapper.Close(); err != nil {
			t.Errorf("Close() error = %v, want nil", err)
		}
	})

	t.Run("Close closer delegates", func(t *testing.T) {
		mock := &mockFullAuditLogger{}
		wrapper := &auditorInterfaceWrapper{AuditLogger: mock}

		if err := wrapper.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
		if len(mock.logs) != 1 || mock.logs[0] != "Close" {
			t.Errorf("Close() should delegate, logs = %v", mock.logs)
		}
	})
}

// ============================================================================
// Slice Parsing Boundary Tests
// ============================================================================

// TestParseSliceElement pins both the error and the boundary behavior of the
// generic element parser: every failure must surface as a *ValidationError
// (not raw strconv errors), enabling uniform handling by callers, and the
// numeric extremes of each element type round-trip exactly.
func TestParseSliceElement(t *testing.T) {
	t.Run("invalid input", func(t *testing.T) {
		tests := []struct {
			name    string
			parse   func() error
			wantErr bool
		}{
			{"string never fails", func() error { _, err := parseSliceElement[string]("anything"); return err }, false},
			{"int invalid", func() error { _, err := parseSliceElement[int]("12x"); return err }, true},
			{"int overflow", func() error { _, err := parseSliceElement[int]("9223372036854775808"); return err }, true},
			{"int64 invalid", func() error { _, err := parseSliceElement[int64]("bad"); return err }, true},
			{"uint negative", func() error { _, err := parseSliceElement[uint]("-1"); return err }, true},
			{"uint64 invalid", func() error { _, err := parseSliceElement[uint64]("1.5"); return err }, true},
			{"float invalid", func() error { _, err := parseSliceElement[float64]("x"); return err }, true},
			{"bool invalid", func() error { _, err := parseSliceElement[bool]("maybe"); return err }, true},
			{"duration invalid", func() error { _, err := parseSliceElement[time.Duration]("notaduration"); return err }, true},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := tt.parse()
				if (err != nil) != tt.wantErr {
					t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
				}
				if tt.wantErr {
					var ve *ValidationError
					if !errors.As(err, &ve) {
						t.Errorf("error = %v (%T), want *ValidationError", err, err)
					}
				}
			})
		}
	})

	t.Run("extreme valid values round-trip", func(t *testing.T) {
		t.Run("int64 extremes", func(t *testing.T) {
			for _, s := range []string{"-9223372036854775808", "9223372036854775807"} {
				v, err := parseSliceElement[int64](s)
				if err != nil {
					t.Fatalf("parseSliceElement[int64](%q) error = %v", s, err)
				}
				if strconv.FormatInt(v, 10) != s {
					t.Errorf("parseSliceElement[int64](%q) = %d, round-trip mismatch", s, v)
				}
			}
		})

		t.Run("uint64 max", func(t *testing.T) {
			v, err := parseSliceElement[uint64]("18446744073709551615")
			if err != nil || v != 18446744073709551615 {
				t.Errorf("parseSliceElement[uint64] max = %d, %v", v, err)
			}
		})

		t.Run("whitespace is trimmed before parsing", func(t *testing.T) {
			v, err := parseSliceElement[int]("  42\t")
			if err != nil || v != 42 {
				t.Errorf("parseSliceElement[int] with whitespace = %d, %v", v, err)
			}
		})
	})
}

// TestParseCommaSeparated pins quoted-element splitting, whitespace
// semantics, and default-value fallback in one suite. Quoted elements — the
// form Marshal emits for slice elements containing ',' or '"' — must split
// back as single elements (see internal.SplitQuotedComma, the parse-side
// counterpart of valueToString's quoting); only UNQUOTED elements are
// trimmed (the GEN-001 alignment with the struct-mapping path); and empty or
// unparseable input falls back to the caller's default, dropping blank
// segments.
func TestParseCommaSeparated(t *testing.T) {
	t.Run("quoted elements split as single elements", func(t *testing.T) {
		got := parseCommaSeparated[string](`"a,b", "he said \"hi\"", plain`)
		want := []string{"a,b", `he said "hi"`, "plain"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("parseCommaSeparated() = %#v, want %#v", got, want)
		}
	})

	t.Run("quoted whitespace preserved, unquoted trimmed", func(t *testing.T) {
		got := parseCommaSeparated[string](`a , "b "`)
		want := []string{"a", "b "}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("parseCommaSeparated() = %#v, want %#v", got, want)
		}

		// Unquoted elements still trim on both sides.
		got = parseCommaSeparated[string](`  a  ,  b  `)
		want = []string{"a", "b"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("parseCommaSeparated() = %#v, want %#v", got, want)
		}
	})

	t.Run("fallback and blank segments", func(t *testing.T) {
		def := []int{7}

		tests := []struct {
			name  string
			value string
			def   []int // nil = call WITHOUT the variadic default argument
			want  []int
		}{
			{"empty without default", "", nil, nil},
			{"empty with default", "", def, def},
			// PIN (unified with "", AD-002 #13): a whitespace-only string trims
			// to no elements, which is the same "no data" as the empty string —
			// it takes the default-value branch instead of returning a non-nil
			// empty slice (the pre-fix contract difference between the two
			// spellings).
			{"whitespace-only without default", " ", nil, nil},
			{"whitespace-only with default", " ", def, def},
			{"invalid element without default", "1,bad,3", nil, nil},
			{"invalid element with default", "1,bad,3", def, def},
			{"blank segments dropped", " 1 , , 2 ,", nil, []int{1, 2}},
			{"all valid", "1,2,3", nil, []int{1, 2, 3}},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				// The no-default rows must OMIT the variadic argument entirely:
				// passing a nil slice would still count as one (empty) default,
				// taking the len(defaultValue) > 0 branches for the wrong reason.
				var got []int
				if tt.def == nil {
					got = parseCommaSeparated[int](tt.value)
				} else {
					got = parseCommaSeparated(tt.value, tt.def)
				}
				if tt.want == nil && got != nil {
					t.Fatalf("parseCommaSeparated(%q) = %v, want nil", tt.value, got)
				}
				if tt.want != nil && !reflect.DeepEqual(got, tt.want) {
					t.Fatalf("parseCommaSeparated(%q) = %v, want %v", tt.value, got, tt.want)
				}
			})
		}
	})
}

// ============================================================================
// Unmarshal Boundary Tests
// ============================================================================

// recordingUnmarshaler implements Unmarshaler to verify that UnmarshalInto
// defers to custom unmarshaling before any reflection takes place.
type recordingUnmarshaler struct {
	got map[string]string
	err error
}

func (u *recordingUnmarshaler) UnmarshalEnv(m map[string]string) error {
	u.got = m
	return u.err
}

func TestUnmarshalInto_UnmarshalerPrecedence(t *testing.T) {
	t.Run("success delegates the map", func(t *testing.T) {
		u := &recordingUnmarshaler{}
		data := map[string]string{"K": "v"}
		if err := UnmarshalInto(data, u); err != nil {
			t.Fatalf("UnmarshalInto() error = %v", err)
		}
		if u.got["K"] != "v" {
			t.Errorf("UnmarshalEnv received %v, want the source map", u.got)
		}
	})

	t.Run("custom error propagates", func(t *testing.T) {
		wantErr := errors.New("custom unmarshal failure")
		u := &recordingUnmarshaler{err: wantErr}
		if err := UnmarshalInto(map[string]string{"K": "v"}, u); !errors.Is(err, wantErr) {
			t.Errorf("UnmarshalInto() error = %v, want %v", err, wantErr)
		}
	})
}

// failingEnvMarshaler implements Marshaler to verify MarshalStruct propagates
// marshaling failures.
type failingEnvMarshaler struct{}

func (failingEnvMarshaler) MarshalEnv() ([]byte, error) {
	return nil, errors.New("marshal exploded")
}

func TestMarshalStruct_MarshalerError(t *testing.T) {
	if _, err := MarshalStruct(failingEnvMarshaler{}); err == nil {
		t.Error("MarshalStruct() should propagate the Marshaler error")
	}
}

func TestUnmarshalStruct_PropagatesParseError(t *testing.T) {
	var target struct {
		K string
	}
	if err := UnmarshalStruct("BROKEN=\"unterminated\n", &target); err == nil {
		t.Error("UnmarshalStruct() should propagate the UnmarshalMap parse error")
	}
}

// TestUnmarshalMap_FormatAutoFallback pins the auto-detection fallback: data
// whose first meaningful line matches no format signature (no ": ", no "=")
// and comment/blank-only data both default to FormatEnv parsing.
// TestUnmarshalMap_FormatAuto pins FormatAuto's behavior in one table: data
// with no format signature (plain words, comments-only) parses as an empty
// .env instead of erroring, and the classifier picks the right parser for
// ambiguous shapes (a ".env line whose value contains ": " classifies as
// .env; a YAML mapping whose value contains "=" classifies as YAML; a bare
// "key:" line with an empty value — the canonical start of a YAML block —
// classifies as YAML instead of falling through to .env).
func TestUnmarshalMap_FormatAuto(t *testing.T) {
	tests := []struct {
		name      string
		data      string
		wantKeys  map[string]string
		wantEmpty bool // empty result expected (no keys)
	}{
		{"content with no format signature", "plainword", map[string]string{}, true},
		{"comments and blanks only", "# a comment\n\n# another\n", map[string]string{}, true},
		{
			"env line with colon-space in value",
			"GREETING=hello: world",
			map[string]string{"GREETING": "hello: world"},
			false,
		},
		{
			"YAML mapping with = in value",
			"connection: host=db\n",
			map[string]string{"CONNECTION": "host=db"},
			false,
		},
		{
			"YAML block with empty-value first key",
			"server:\n  port: 1\n",
			map[string]string{"SERVER_PORT": "1"},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := UnmarshalMap(tt.data, FormatAuto)
			if err != nil {
				t.Fatalf("UnmarshalMap(%q) error = %v", tt.data, err)
			}
			if tt.wantEmpty && len(got) != 0 {
				t.Errorf("UnmarshalMap(%q) = %v, want an empty map", tt.data, got)
				return
			}
			for k, want := range tt.wantKeys {
				if got[k] != want {
					t.Errorf("UnmarshalMap(%q)[%s] = %q, want %q", tt.data, k, got[k], want)
				}
			}
			if len(got) != len(tt.wantKeys) {
				t.Errorf("UnmarshalMap(%q) = %v, want keys %v", tt.data, got, tt.wantKeys)
			}
		})
	}
}

// TestUnmarshalMap_EnvQuoteSemantics pins the .env quote-semantics fixes end
// to end through the public parse path (parseString uses the same Parse as
// file loading): a trailing " #…" comment after a quoted value is accepted,
// single-quoted values are exempt from variable expansion, a double-quoted \$\
// survives expansion as one literal dollar, and unknown escapes keep their
// backslash.
func TestUnmarshalMap_EnvQuoteSemantics(t *testing.T) {
	content := strings.Join([]string{
		`PASSWORD='my$ecret'`,
		`NAME="world"`,
		`GREET="hello $NAME" # trailing comment`,
		`PRICE="cost: \$5"`,
		`DIR="C:\Users\foo"`,
		``,
	}, "\n")

	m, err := UnmarshalMap(content)
	if err != nil {
		t.Fatalf("UnmarshalMap() error = %v", err)
	}
	if got := m["PASSWORD"]; got != "my$ecret" {
		t.Errorf("PASSWORD = %q, want literal %q (single quotes suppress expansion)", got, "my$ecret")
	}
	if got := m["GREET"]; got != "hello world" {
		t.Errorf("GREET = %q, want %q (trailing comment stripped, reference expanded)", got, "hello world")
	}
	if got := m["PRICE"]; got != "cost: $5" {
		t.Errorf("PRICE = %q, want %q (escaped dollar survives expansion)", got, "cost: $5")
	}
	if got := m["DIR"]; got != `C:\Users\foo` {
		t.Errorf("DIR = %q, want %q (unknown escape keeps its backslash)", got, `C:\Users\foo`)
	}
}

// TestUnmarshalMap_YAMLSequenceRootAndSingleQuotes pins the YAML-side fixes:
// a root-level sequence errors instead of loading as an empty map, and
// single-quoted scalars keep backslashes literally.
func TestUnmarshalMap_YAMLSequenceRootAndSingleQuotes(t *testing.T) {
	if _, err := UnmarshalMap("- a\n- b\n", FormatYAML); err == nil {
		t.Error("UnmarshalMap(root sequence, YAML) succeeded, want an error naming the mapping requirement")
	} else if !strings.Contains(err.Error(), "mapping") {
		t.Errorf("error = %v, want it to name the root-mapping requirement", err)
	}

	m, err := UnmarshalMap("dir: 'C:\\Users\\app'\n", FormatYAML)
	if err != nil {
		t.Fatalf("UnmarshalMap(single-quoted backslashes) error = %v", err)
	}
	if got := m["DIR"]; got != `C:\Users\app` {
		t.Errorf("DIR = %q, want %q (single-quoted backslashes are literal)", got, `C:\Users\app`)
	}
}

// TestUnmarshalMap_BOMStripped pins UTF-8 BOM handling at all three format
// entry points: a leading EF BB BF (Windows Notepad / PowerShell Out-File
// default) previously made the .env first key fail validation with a
// misleading non-ASCII error and made JSON error as invalid syntax.
// TestUnmarshalMap_BOMStripped pins that a UTF-8 BOM is stripped at every
// format entry point instead of corrupting the first key.
func TestUnmarshalMap_BOMStripped(t *testing.T) {
	const bom = "\xEF\xBB\xBF"

	tests := []struct {
		name    string
		data    string
		format  FileFormat
		wantKey string
		want    string
	}{
		{"env", bom + "KEY=value\n", FormatAuto, "KEY", "value"},
		{"json", bom + `{"a":"b"}`, FormatJSON, "A", "b"},
		{"yaml", bom + "a: b\n", FormatYAML, "A", "b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := UnmarshalMap(tt.data, tt.format)
			if err != nil {
				t.Fatalf("UnmarshalMap(%s with BOM) error = %v", tt.name, err)
			}
			if m[tt.wantKey] != tt.want {
				t.Errorf("%s = %q, want %q", tt.wantKey, m[tt.wantKey], tt.want)
			}
		})
	}
}

// TestMarshalEnv_DollarRoundTrip pins SEC-009 (CWE-150/74): a value containing
// a dollar reference is quoted and escaped so a Marshal→Unmarshal round trip
// does not re-expand it (ExpandVariables defaults on).
func TestMarshalEnv_DollarRoundTrip(t *testing.T) {
	original := map[string]string{
		"K": "cost $5",
		"H": "${HOME}/app",
	}
	out, err := Marshal(original)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if !strings.Contains(out, `cost \$5`) || !strings.Contains(out, `\${HOME}/app`) {
		t.Errorf("dollar references not escaped in output:\n%s", out)
	}
	back, err := UnmarshalMap(out)
	if err != nil {
		t.Fatalf("UnmarshalMap() error = %v", err)
	}
	for k, want := range original {
		if back[k] != want {
			t.Errorf("round trip %s = %q, want %q (dollar must be literal)", k, back[k], want)
		}
	}
}

// TestMarshalEnv_RoundTripYamlSyntax pins the null/~ quoting guard on the
// .env writer: bare "null" and "~" values previously collapsed to the empty
// string when the output was reloaded under AllowYamlSyntax (the
// DevelopmentConfig preset ships it enabled). Number-like and boolean text
// passes through unchanged and stays bare.
func TestMarshalEnv_RoundTripYamlSyntax(t *testing.T) {
	out, err := Marshal(map[string]string{"A": "null", "B": "~", "C": "8080", "D": "true"})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if !strings.Contains(out, `A="null"`) || !strings.Contains(out, `B="~"`) {
		t.Errorf("null/~ not quoted in output:\n%s", out)
	}
	if !strings.Contains(out, "C=8080") || !strings.Contains(out, "D=true") {
		t.Errorf("passthrough values needlessly quoted:\n%s", out)
	}

	cfg := DefaultConfig()
	cfg.AllowYamlSyntax = true
	m, err := UnmarshalMapWithConfig(cfg, out)
	if err != nil {
		t.Fatalf("UnmarshalMapWithConfig() error = %v", err)
	}
	for k, want := range map[string]string{"A": "null", "B": "~", "C": "8080", "D": "true"} {
		if m[k] != want {
			t.Errorf("round trip %s = %q, want %q", k, m[k], want)
		}
	}
}

// TestUnmarshalMap_YAMLOddIndents pins column-based nesting: 1-space and
// 3-space children previously aliased their parent's level (the width/2
// truncation), silently re-parenting keys in hand-edited files.
func TestUnmarshalMap_YAMLOddIndents(t *testing.T) {
	m, err := UnmarshalMap("a:\n b: 1\nc: 2\n", FormatYAML)
	if err != nil {
		t.Fatalf("UnmarshalMap(1-space indent) error = %v", err)
	}
	if m["A_B"] != "1" || m["C"] != "2" || len(m) != 2 {
		t.Errorf("1-space indent: got %v, want {A_B:1, C:2}", m)
	}

	m, err = UnmarshalMap("a:\n  b:\n   c: 1\n", FormatYAML)
	if err != nil {
		t.Fatalf("UnmarshalMap(3-space indent) error = %v", err)
	}
	if m["A_B_C"] != "1" || len(m) != 1 {
		t.Errorf("3-space indent: got %v, want {A_B_C:1}", m)
	}
}

// TestUnmarshalMap_MaxDepthOneLoadsFlatDocuments pins the depth clamp: a
// literal JSONMaxDepth/YAMLMaxDepth of 1 passes Config.Validate, but the
// flattener checks depth at entry for every value (leaves sit at walker
// depth >= 1), so a flat document previously failed with a depth error —
// a validated configuration that could not load anything. Depth 1 now
// degrades to "one container level", the shallowest useful setting.
func TestUnmarshalMap_MaxDepthOneLoadsFlatDocuments(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Filenames = nil
	cfg.JSONMaxDepth = 1
	cfg.YAMLMaxDepth = 1

	m, err := UnmarshalMapWithConfig(cfg, `{"host":"example.com","port":"8080"}`, FormatJSON)
	if err != nil {
		t.Fatalf("UnmarshalMapWithConfig(JSON, depth 1) error = %v; flat documents must load", err)
	}
	if m["HOST"] != "example.com" || m["PORT"] != "8080" {
		t.Errorf("flat JSON result = %v, want host/port entries", m)
	}

	m, err = UnmarshalMapWithConfig(cfg, "host: example.com\nport: 8080\n", FormatYAML)
	if err != nil {
		t.Fatalf("UnmarshalMapWithConfig(YAML, depth 1) error = %v; flat documents must load", err)
	}
	if m["HOST"] != "example.com" || m["PORT"] != "8080" {
		t.Errorf("flat YAML result = %v, want host/port entries", m)
	}

	// Deep documents still enforce the (clamped) limit: the flattened depth
	// of the leaf is 3, beyond the clamped 2.
	if _, err := UnmarshalMapWithConfig(cfg, `{"a":{"b":{"c":"deep"}}}`, FormatJSON); err == nil {
		t.Error("depth-3 nesting must still exceed the clamped limit of 1 container level")
	}
}

// ============================================================================
// Component boundary unit pins (FIX-001 coverage pass)
// ============================================================================

// TestComponentFactory_Adapters_MinimalComponents drives the cached-adapter
// builders' fallback branches directly: a factory holding minimal components
// (which construction never produces, since customs are wrapped and built-ins
// satisfy the full interfaces) must come out wrapped in the interface
// adapters, with calls still delegating.
func TestComponentFactory_Adapters_MinimalComponents(t *testing.T) {
	cfg := DefaultConfig()
	factory := cfg.buildComponentFactory()
	defer func() { _ = factory.Close() }() // best-effort cleanup

	// mockLineKeyValidator implements only ValidateKey, so the factory's
	// cached-adapter builder must take its minimal-validator wrapper branch.
	factory.validator = &mockLineKeyValidator{}
	v := factory.buildValidatorAdapter()
	if _, ok := v.(*validatorInterfaceWrapper); !ok {
		t.Fatalf("buildValidatorAdapter() = %T, want *validatorInterfaceWrapper", v)
	}
	if err := v.ValidateKey("TEST_KEY"); err != nil {
		t.Errorf("wrapped ValidateKey() error = %v, want delegated nil", err)
	}
	// The adapter fills the missing capabilities per its documented contract.
	if err := v.ValidateRequired(map[string]bool{"K": true}); !errors.Is(err, ErrValidateRequiredUnsupported) {
		t.Errorf("wrapped ValidateRequired() = %v, want ErrValidateRequiredUnsupported", err)
	}

	// minimalOnlyAuditor (panic_safety_test.go) implements LogError only.
	factory.auditor = &minimalOnlyAuditor{}
	a := factory.buildAuditorAdapter()
	if _, ok := a.(*auditorInterfaceWrapper); !ok {
		t.Fatalf("buildAuditorAdapter() = %T, want *auditorInterfaceWrapper", a)
	}
	if err := a.LogError(ActionSet, "K", "r"); err != nil {
		t.Errorf("wrapped LogError() error = %v, want delegated nil", err)
	}

	// The healthy full-component path returns the components unwrapped.
	fullCfg := DefaultConfig()
	fullFactory := fullCfg.buildComponentFactory()
	defer func() { _ = fullFactory.Close() }() // best-effort cleanup
	if fv := fullFactory.buildValidatorAdapter(); fv == nil {
		t.Error("buildValidatorAdapter() = nil for the built-in validator")
	}
	if fa, ok := fullFactory.buildAuditorAdapter().(*internal.Auditor); !ok || fa == nil {
		t.Errorf("buildAuditorAdapter() = %T, want the built-in *internal.Auditor unwrapped", fullFactory.buildAuditorAdapter())
	}
}

// TestNeedsRequiredCheck pins both branches of the parse-time required-check
// gate: capability-less validators keep the conservative always-check, a
// validator reporting no required keys skips it, and the wrapped form reads
// through the wrapper's capability snapshot.
func TestNeedsRequiredCheck(t *testing.T) {
	if !needsRequiredCheck(&minimalMockValidator{}) {
		t.Error("needsRequiredCheck(capability-less) = false, want true (conservative default)")
	}
	if needsRequiredCheck(newRecoveringValidator(&capabilityProbeValidator{reqKeys: false})) {
		t.Error("needsRequiredKeys=false wrapped) = true, want false (capability forwarded)")
	}
	if !needsRequiredCheck(newRecoveringValidator(&capabilityProbeValidator{reqKeys: true})) {
		t.Error("needsRequiredKeys=true wrapped) = false, want true")
	}
}

// TestClearInternCache pins the exported cache reset: after clearing, parsing
// still produces identical results (the cache is a pure optimization), and a
// subsequent parse repopulates it without error.
func TestClearInternCache(t *testing.T) {
	yamlData := "alpha: 1\nbeta: two\ngamma: ${alpha}\n"
	cfg := DefaultConfig()
	cfg.ExpandVariables = true

	first, err := UnmarshalMapWithConfig(cfg, yamlData, FormatYAML)
	if err != nil {
		t.Fatalf("parse before clear: err = %v", err)
	}

	ClearInternCache()

	second, err := UnmarshalMapWithConfig(cfg, yamlData, FormatYAML)
	if err != nil {
		t.Fatalf("parse after clear: err = %v", err)
	}
	if len(first) != len(second) {
		t.Fatalf("map size changed across cache clear: %d vs %d", len(first), len(second))
	}
	for k, v := range first {
		if second[k] != v {
			t.Errorf("key %s = %q after clear, want %q", k, second[k], v)
		}
	}
}

// closeTrackingWriter records whether Close was called — the observation
// point for one-shot audit-plumbing ownership.
type closeTrackingWriter struct {
	buf    strings.Builder
	closed bool
}

func (w *closeTrackingWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errors.New("write on closed writer")
	}
	return w.buf.Write(p)
}

func (w *closeTrackingWriter) Close() error {
	w.closed = true
	return nil
}

// TestOneShot_DoesNotCloseUserAuditHandler pins the one-shot ownership rule:
// UnmarshalMapWithConfig / UnmarshalYAMLDocumentsWithConfig never close
// user-owned audit plumbing. Factory.Close tears the auditor down (and
// through it the handler's writer); the skip guard previously covered only
// CustomAuditor, so a shared AuditHandler was closed as a side effect of the
// FIRST call returning and every later call's audit events were silently
// dropped.
func TestOneShot_DoesNotCloseUserAuditHandler(t *testing.T) {
	w := &closeTrackingWriter{}
	cfg := DefaultConfig()
	cfg.AuditHandler = NewJSONAuditHandler(w)
	cfg.AuditEnabled = true

	for i := 1; i <= 2; i++ {
		if _, err := UnmarshalMapWithConfig(cfg, "A=1\n", FormatEnv); err != nil {
			t.Fatalf("call %d: UnmarshalMapWithConfig() error = %v", i, err)
		}
	}
	if w.closed {
		t.Error("one-shot parse closed the user-supplied AuditHandler's writer")
	}
	if w.buf.Len() == 0 {
		t.Error("no audit events recorded — the handler was dead by the second call")
	}

	// Same rule for the multi-document one-shot.
	if _, err := UnmarshalYAMLDocumentsWithConfig(cfg, "a: 1\n"); err != nil {
		t.Fatalf("UnmarshalYAMLDocumentsWithConfig() error = %v", err)
	}
	if w.closed {
		t.Error("multi-document one-shot parse closed the user-supplied AuditHandler's writer")
	}
}

// TestUnmarshalYAMLDocumentsWithConfig_ZeroAndFactoryError pins the one-shot
// multi-document API's remaining branches: a passed zero Config is replaced
// by DefaultConfig, and a parser factory returning an error makes the call
// fail — with the parser the factory handed back alongside the error CLOSED
// (createParsers' resource-cleanup branch for erroring factories).
func TestUnmarshalYAMLDocumentsWithConfig_ZeroAndFactoryError(t *testing.T) {
	docs, err := UnmarshalYAMLDocumentsWithConfig(Config{}, "a: 1\n---\nb: 2\n")
	if err != nil {
		t.Fatalf("UnmarshalYAMLDocumentsWithConfig(zero Config) error = %v", err)
	}
	if len(docs) != 2 || docs[0]["A"] != "1" || docs[1]["B"] != "2" {
		t.Errorf("docs = %v, want two documents through the default config", docs)
	}

	factoryErr := errors.New("factory boom")
	closed := false
	if err := ForceRegisterParser(FormatYAML, func(cfg Config, factory *ComponentFactory) (EnvParser, error) {
		return closableParser{closed: &closed}, factoryErr // parser AND error: the parser must be closed
	}); err != nil {
		t.Fatalf("ForceRegisterParser() error = %v", err)
	}
	defer func() {
		// Restore the built-in YAML parser — the registry is process-global.
		_ = ForceRegisterParser(FormatYAML, func(cfg Config, factory *ComponentFactory) (EnvParser, error) {
			return newYAMLParserWithFactory(cfg, factory)
		})
	}()

	if _, err := UnmarshalYAMLDocumentsWithConfig(DefaultConfig(), "a: 1\n"); err == nil || !errors.Is(err, factoryErr) {
		t.Errorf("UnmarshalYAMLDocumentsWithConfig(failing factory) = %v, want the factory error", err)
	}
	if !closed {
		t.Error("parser returned alongside the factory error was not closed")
	}
}

// TestUnmarshalYAMLDocumentsWithConfig_NilParserFromFactory pins the
// nil-parser containment contract: a registered YAML factory that returns
// (nil, nil) is wrapped like any custom parser, so the nil inner surfaces as
// a contained panic-error from the one-shot API — never a process crash.
func TestUnmarshalYAMLDocumentsWithConfig_NilParserFromFactory(t *testing.T) {
	if err := ForceRegisterParser(FormatYAML, func(cfg Config, factory *ComponentFactory) (EnvParser, error) {
		return nil, nil // user error: a factory without a parser
	}); err != nil {
		t.Fatalf("ForceRegisterParser() error = %v", err)
	}
	defer func() {
		// Restore the built-in YAML parser — the registry is process-global.
		_ = ForceRegisterParser(FormatYAML, func(cfg Config, factory *ComponentFactory) (EnvParser, error) {
			return newYAMLParserWithFactory(cfg, factory)
		})
	}()

	_, err := UnmarshalYAMLDocumentsWithConfig(DefaultConfig(), "a: 1\n")
	if err == nil {
		t.Fatal("UnmarshalYAMLDocumentsWithConfig() error = nil, want the contained nil-parser error")
	}
	if !strings.Contains(err.Error(), "panicked") {
		t.Errorf("error = %v, want a contained panic error naming the nil inner", err)
	}
}
