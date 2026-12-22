package env

// Structured-format (JSON/YAML) surface tests, merged from the former
// structured_parser_test.go and yaml_public_test.go:
//
//   - validateResult, the shared validation gate for both structured parsers,
//     plus the reader, buffer-pool and parse-result boundaries;
//   - the config-driven one-shot contract (UnmarshalMapWithConfig /
//     UnmarshalStructWithConfig): duplicate-key policy, limits, expansion,
//     number rendering, prefix filter;
//   - the public YAML surface: multi-document parsing, subset rejections,
//     cookie-style values under dotted keys, the struct-tag chain, nested
//     marshal output with literal blocks, and the streaming
//     YAMLDecoder/YAMLEncoder pair.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// makeManyYAML returns a YAML document with n distinct scalar keys, used to
// exceed a small MaxVariables cap.
func makeManyYAML(n int) string {
	var sb strings.Builder
	for i := range n {
		sb.WriteString("KEY_")
		sb.WriteString(strconv.Itoa(i))
		sb.WriteString(": v\n")
	}
	return sb.String()
}

// rmLoad loads one file (name + content) through the public API with a
// DefaultConfig over the in-memory file system, failing the test on any load
// error. Shared by the default-limits and colon-space suites.
func rmLoad(t *testing.T, filename, content string) *Loader {
	t.Helper()
	fs := newTestFileSystem()
	fs.files[filename] = content

	cfg := DefaultConfig()
	cfg.FileSystem = fs
	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = loader.Close() })
	if err := loader.LoadFiles(filename); err != nil {
		t.Fatalf("LoadFiles(%q) error = %v", filename, err)
	}
	return loader
}

// This section exercises structuredParserConfig.validateResult
// (structured_parser.go), the shared validation gate used by both the JSON
// and YAML parsers. Each case drives a real LoadFiles parse so the behavior
// is verified end-to-end through the public API.
func TestStructuredParser_ValidateResult(t *testing.T) {
	tests := []struct {
		name      string
		filename  string
		content   string
		configFn  func(*Config)
		wantErr   bool
		wantField string // expected ValidationError.Field; "" skips the field check
	}{
		{
			name:      "yaml max variables exceeded",
			filename:  "many.yaml",
			content:   makeManyYAML(50),
			configFn:  func(c *Config) { c.MaxVariables = 10 },
			wantErr:   true,
			wantField: "variables",
		},
		{
			name:      "json invalid key character rejected",
			filename:  "badkey.json",
			content:   `{"KEY!": "v"}`,
			wantErr:   true,
			wantField: "key",
		},
		{
			name:      "yaml invalid key (space) rejected",
			filename:  "badkey.yaml",
			content:   "\"bad key\": v\n",
			wantErr:   true,
			wantField: "key",
		},
		{
			// A value longer than MaxValueLength exercises the ValidateValues ->
			// ValidateValue error path. (DefaultConfig already sets
			// ValidateValues=true; we only shrink the length cap.)
			name:      "json value exceeds MaxValueLength",
			filename:  "badval.json",
			content:   `{"K": "abcdefghij"}`,
			configFn:  func(c *Config) { c.MaxValueLength = 3 },
			wantErr:   true,
			wantField: "value",
		},
		{
			// Fail-closed baseline (D-002/M-1): control characters are
			// rejected even with ValidateValues disabled — the .env parse
			// path has never had a switch for them.
			name:      "json control char rejected with ValidateValues disabled",
			filename:  "nulval.json",
			content:   "{\"K\": \"bad\\u0000value\"}",
			configFn:  func(c *Config) { c.ValidateValues = false },
			wantErr:   true,
			wantField: "value",
		},
		{
			name:      "yaml control char rejected with ValidateValues disabled",
			filename:  "nulval.yaml",
			content:   "K: \"bad\x01value\"\n",
			configFn:  func(c *Config) { c.ValidateValues = false },
			wantErr:   true,
			wantField: "value",
		},
		{
			name:     "json required key missing",
			filename: "reqmissing.json",
			content:  `{"PRESENT": "v"}`,
			configFn: func(c *Config) { c.RequiredKeys = []string{"MISSING"} },
			wantErr:  true,
		},
		{
			name:     "json required key present succeeds",
			filename: "reqok.json",
			content:  `{"REQUIRED": "v"}`,
			configFn: func(c *Config) { c.RequiredKeys = []string{"REQUIRED"} },
			wantErr:  false,
		},
		{
			name:     "yaml happy path parses cleanly",
			filename: "ok.yaml",
			content:  "NAME: env\nPORT: \"8080\"\n",
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			fs := newTestFileSystem()
			fs.files[tt.filename] = tt.content
			cfg.FileSystem = fs
			if tt.configFn != nil {
				tt.configFn(&cfg)
			}

			loader, err := New(cfg)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			defer func() { _ = loader.Close() }() // best-effort cleanup

			err = loader.LoadFiles(tt.filename)
			if tt.wantErr {
				if err == nil {
					t.Fatal("LoadFiles() error = nil, want a validation error")
				}
				if tt.wantField != "" {
					var ve *ValidationError
					if !errors.As(err, &ve) {
						t.Errorf("error is not a *ValidationError: %T (%v)", err, err)
					} else if ve.Field != tt.wantField {
						t.Errorf("ValidationError.Field = %q, want %q", ve.Field, tt.wantField)
					}
				}
				return
			}
			if err != nil {
				t.Errorf("LoadFiles() error = %v, want nil", err)
			}
		})
	}
}

// TestStructuredParser_DefaultLimitsAccommodateRealisticConfigs pins the
// DefaultConfig limits sized in FIX-008: structured configs flatten into
// compound keys (65-128 chars), nest 10-20 levels (OpenAPI-style documents),
// and credential-export files reach hundreds of entries at 2-8KB each. Every
// case below failed under the previous defaults (64-char keys, depth 10,
// 500 variables, 2MB files). The long-credential subtest additionally pins
// the DefaultConfig line limit: single-line credential values (browser
// cookie exports, JWTs) commonly reach 2-8KB and must load under DefaultConfig
// without custom limits — its ~2119-char line would have been rejected by a
// 1024-char default.
func TestStructuredParser_DefaultLimitsAccommodateRealisticConfigs(t *testing.T) {
	t.Run("89-char flattened key from nested map", func(t *testing.T) {
		loader := rmLoad(t, "keylen.yaml",
			"providers:\n  gateway:\n    upstream:\n      pools:\n        primary:\n          connection:\n            max_idle_seconds: 30\n")
		if got := loader.GetString("providers.gateway.upstream.pools.primary.connection.max_idle_seconds"); got != "30" {
			t.Errorf("GetString(long flattened key) = %q, want %q", got, "30")
		}
	})

	t.Run("12-level nesting", func(t *testing.T) {
		var sb strings.Builder
		for i := 0; i < 12; i++ {
			sb.WriteString(strings.Repeat("  ", i))
			fmt.Fprintf(&sb, "level%d:\n", i)
		}
		sb.WriteString(strings.Repeat("  ", 12) + "leaf: value\n")

		loader := rmLoad(t, "deep.yaml", sb.String())
		if got := loader.GetString("level0.level1.level2.level3.level4.level5.level6.level7.level8.level9.level10.level11.leaf"); got != "value" {
			t.Errorf("GetString(deep leaf) = %q, want %q", got, "value")
		}
	})

	t.Run("600 variables", func(t *testing.T) {
		var sb strings.Builder
		for i := 0; i < 600; i++ {
			fmt.Fprintf(&sb, "domain%03d.com: cookie-value-%d\n", i, i)
		}
		loader := rmLoad(t, "many.yaml", sb.String())
		if got := loader.Len(); got != 600 {
			t.Errorf("Len() = %d, want 600", got)
		}
	})

	t.Run("2.25MB file of credential-sized values", func(t *testing.T) {
		var sb strings.Builder
		filler := strings.Repeat("x", 5000)
		for i := 0; i < 450; i++ {
			fmt.Fprintf(&sb, "domain%03d.com: %s\n", i, filler)
		}
		loader := rmLoad(t, "big.yaml", sb.String())
		if got := loader.Len(); got != 450 {
			t.Errorf("Len() = %d, want 450", got)
		}
	})

	t.Run("single-line credential value fits default line limit", func(t *testing.T) {
		value := "session=" + strings.Repeat("a", 2100) + "; flag=1"
		loader := rmLoad(t, "config.yaml", "apnews.com: "+value)
		if got := loader.GetString("apnews.com"); got != value {
			t.Errorf("GetString(\"apnews.com\") length = %d, want %d", len(got), len(value))
		}
	})
}

// TestYAMLParser_ColonSpaceInValues verifies end-to-end that a colon+space
// inside a value — most commonly an embedded JSON blob with ": " separators,
// like a cookie carrying g_state={"i_l": 0} — no longer breaks parsing.
// Previously the lexer misread the value as a key and the resulting bogus
// key failed validation, rejecting the whole file.
func TestYAMLParser_ColonSpaceInValues(t *testing.T) {
	t.Run("cookie string embedding spaced JSON stays one value", func(t *testing.T) {
		want := `Code=abc; Visitor=v; g_state={"i_l": 0, "i_e": {"enable_itp_optimization": 24}, "i_t": 1792402790803}`
		loader := rmLoad(t, "config.yaml", "apnews.com: "+want+"\n")
		if got := loader.GetString("apnews.com"); got != want {
			t.Errorf("GetString(\"apnews.com\") = %q, want %q", got, want)
		}
	})

	t.Run("value that is spaced JSON flattens inline", func(t *testing.T) {
		loader := rmLoad(t, "config.yaml", "g_state: {\"i_l\": 0, \"i_e\": {\"x\": 1}, \"list\": [1, 2]}\n")
		want := map[string]string{
			"G_STATE_I_L":    "0",
			"G_STATE_I_E_X":  "1",
			"G_STATE_LIST_0": "1",
			"G_STATE_LIST_1": "2",
		}
		for k, w := range want {
			if got := loader.GetString(k); got != w {
				t.Errorf("GetString(%q) = %q, want %q", k, got, w)
			}
		}
	})

	t.Run("colon and hash inside JSON strings are preserved", func(t *testing.T) {
		want := `{"note": "a: b # c", "brace": "}"}`
		loader := rmLoad(t, "config.yaml", "cfg: "+want+"\n")
		if got := loader.GetString("CFG_NOTE"); got != "a: b # c" {
			t.Errorf("GetString(\"CFG_NOTE\") = %q, want %q", got, "a: b # c")
		}
		if got := loader.GetString("CFG_BRACE"); got != "}" {
			t.Errorf("GetString(\"CFG_BRACE\") = %q, want %q", got, "}")
		}
	})

	t.Run("comment after closed flow region", func(t *testing.T) {
		loader := rmLoad(t, "config.yaml", "g_state: {\"i_l\": 0} # trailing note\n")
		if got := loader.GetString("G_STATE_I_L"); got != "0" {
			t.Errorf("GetString(\"G_STATE_I_L\") = %q, want %q", got, "0")
		}
	})

	t.Run("depth-0 colon-space is rejected, not split", func(t *testing.T) {
		// A ": " at flow depth 0 still terminates the scalar, but the line no
		// longer splits into two entries: a plain value may not carry ": ",
		// so "outer: inner: value" is a mapping error (PyYAML reports
		// "mapping values are not allowed here"). Previously OUTER silently
		// became "" and INNER "value" — one entry's data split across two
		// keys with no error. Quoting keeps the value literal.
		cfg := DefaultConfig()
		fs := newTestFileSystem()
		fs.files["config.yaml"] = "outer: inner: value\n"
		cfg.FileSystem = fs
		loader, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		defer func() { _ = loader.Close() }() // best-effort cleanup
		if err := loader.LoadFiles("config.yaml"); err == nil {
			t.Fatal("LoadFiles() error = nil, want an error for an unquoted ': ' in a plain value")
		}

		quoted := rmLoad(t, "config.yaml", "outer: 'inner: value'\n")
		if got := quoted.GetString("OUTER"); got != "inner: value" {
			t.Errorf("GetString(\"OUTER\") = %q, want %q", got, "inner: value")
		}
		if got := quoted.GetString("INNER"); got != "" {
			t.Errorf("GetString(\"INNER\") = %q, want empty (a quoted value must not split)", got)
		}
	})
}

// TestReadAllInto covers the buffer-growth and read-error paths of the
// structured-parser file reader directly.
func TestReadAllInto(t *testing.T) {
	t.Run("grows buffer beyond initial capacity", func(t *testing.T) {
		content := strings.Repeat("x", 2048)
		buf, err := readAllInto(make([]byte, 0, 64), strings.NewReader(content))
		if err != nil {
			t.Fatalf("readAllInto() error = %v", err)
		}
		if string(buf) != content {
			t.Errorf("readAllInto() read %d bytes, want %d", len(buf), len(content))
		}
	})

	t.Run("read error is returned", func(t *testing.T) {
		wantErr := errors.New("disk failure")
		// Same contract as "returns partially-filled buffer on error" below,
		// kept for the plain errors.Is path with a non-nil partial prefix.
		_, err := readAllInto(make([]byte, 0, 64), io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(wantErr)))
		if !errors.Is(err, wantErr) {
			t.Errorf("readAllInto() error = %v, want %v", err, wantErr)
		}
	})

	t.Run("empty reader returns empty buffer", func(t *testing.T) {
		buf, err := readAllInto(make([]byte, 0, 64), strings.NewReader(""))
		if err != nil {
			t.Fatalf("readAllInto() error = %v", err)
		}
		if len(buf) != 0 {
			t.Errorf("readAllInto() = %d bytes, want 0", len(buf))
		}
	})

	t.Run("zero-capacity buffer grows from the 512-byte floor", func(t *testing.T) {
		buf, err := readAllInto(make([]byte, 0), strings.NewReader("hello"))
		if err != nil {
			t.Fatalf("readAllInto() error = %v", err)
		}
		if string(buf) != "hello" {
			t.Errorf("readAllInto() = %q, want %q", buf, "hello")
		}
	})

	// Pins the readAllInto contract the structured-parse error path relies
	// on: on error it must return the partially-filled buffer, not nil, so
	// the caller can clear it before pooling. Regression: the error path in
	// structuredParseResult previously pooled the untouched original pointer,
	// whose zero length made clear() a no-op and left raw file contents
	// resident in readerBufferPool.
	t.Run("returns partially-filled buffer on error", func(t *testing.T) {
		secret := []byte("PASSWORD=supersecret-value")
		wantErr := errors.New("read failed")
		buf := make([]byte, 0, 64)

		data, err := readAllInto(buf, &partialReader{data: secret, err: wantErr})
		if !errors.Is(err, wantErr) {
			t.Fatalf("readAllInto() error = %v, want %v", err, wantErr)
		}
		if data == nil {
			t.Fatal("readAllInto() returned nil buffer on error; caller cannot clear pooled memory")
		}
		if string(data) != string(secret) {
			t.Errorf("partial data = %q, want %q", data, secret)
		}
	})

	// SEC-003 + SEC-008: a panicking user Read surfaces as an error carrying
	// the same partially-filled buffer. The recover runs while the running
	// slice is still reachable, so the caller's putReaderBuffer clears the
	// secret-bearing contents instead of losing the array un-wiped to GC —
	// the pre-fix containment layer converted the panic but dropped the
	// buffer entirely.
	t.Run("panicking reader surfaces error with partial buffer", func(t *testing.T) {
		secret := []byte("PASSWORD=supersecret-value")
		buf := make([]byte, 0, 64)

		data, err := readAllInto(buf, &panickingPartialReader{data: secret})
		if err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Fatalf("readAllInto(panicking reader) error = %v, want contained panic error", err)
		}
		if data == nil {
			t.Fatal("readAllInto() returned nil buffer on panic; caller cannot clear pooled memory")
		}
		if string(data) != string(secret) {
			t.Errorf("partial data = %q, want %q", data, secret)
		}
	})
}

// panickingPartialReader delivers data once, then panics — a user reader
// whose Read fails by panicking after a partial transfer.
type panickingPartialReader struct {
	data []byte
	done bool
}

func (r *panickingPartialReader) Read(p []byte) (int, error) {
	if r.done {
		panic("reader boom")
	}
	r.done = true
	return copy(p, r.data), nil
}

// TestReaderBufferPool_Boundary covers the defensive paths of the structured
// parser's reader buffer pool: nil puts, oversized buffers refused entry, and
// the fallback allocation when the pool returns an unexpected type.
func TestReaderBufferPool_Boundary(t *testing.T) {
	t.Run("nil buffer is ignored", func(t *testing.T) {
		putReaderBuffer(nil) // must not panic
	})

	t.Run("oversized buffer is not pooled", func(t *testing.T) {
		big := make([]byte, 0, maxPooledReaderBufferSize+1)
		putReaderBuffer(&big)
		// No observable assertion: the contract is that the oversized buffer is
		// simply dropped, and the pool's buffers stay ≤ maxPooledReaderBufferSize.
	})

	t.Run("unexpected pool type falls back to a fresh buffer", func(t *testing.T) {
		readerBufferPool.Put(new(int)) // poison the pool with a foreign type
		buf := getReaderBuffer()
		if cap(*buf) != 64*1024 {
			t.Errorf("fallback buffer capacity = %d, want %d", cap(*buf), 64*1024)
		}
		putReaderBuffer(buf) // restore a well-typed buffer to the pool
	})
}

// TestStructuredParseResult_Boundaries drives the remaining structured-parse
// branches directly: generic (non-limit) read errors passed through unwrapped,
// the ErrLineTooLong branch (minified single-line JSON above MaxLineLength),
// MaxKeyLength enforcement, and the audit-enabled duration log on success.
func TestStructuredParseResult_Boundaries(t *testing.T) {
	t.Run("generic read error is returned as-is", func(t *testing.T) {
		wantErr := errors.New("device not ready")
		c := &structuredParserConfig{config: DefaultConfig(), auditor: &mockFullAuditLogger{}}

		_, err := c.structuredParseResult(&partialReader{data: []byte("{"), err: wantErr}, "f.json", "JSON",
			func([]byte) (map[string]string, error) { return nil, nil })
		if !errors.Is(err, wantErr) {
			t.Errorf("structuredParseResult() error = %v, want the raw %v", err, wantErr)
		}
	})

	// The ErrLineTooLong branch of structuredParseResult was previously
	// untested (only ErrFileTooLarge was). A minified JSON document is ONE
	// line for the MaxLineLength check regardless of format; the failure is
	// wrapped in a FileError with Op "size_check" whose chain carries
	// ErrLineTooLong (the sentinel-level wiring of this same path is pinned
	// in TestSentinelErrorWiring).
	t.Run("minified single-line JSON above MaxLineLength wraps ErrLineTooLong", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxLineLength = 64
		c := &structuredParserConfig{config: cfg, auditor: &mockFullAuditLogger{}}

		minified := `{"KEY":"` + strings.Repeat("x", 200) + `"}` // one line, > MaxLineLength
		_, err := c.structuredParseResult(strings.NewReader(minified), "f.json", "JSON",
			func([]byte) (map[string]string, error) { return nil, nil })
		if err == nil {
			t.Fatal("structuredParseResult() error = nil, want ErrLineTooLong")
		}
		var fe *FileError
		if !errors.As(err, &fe) {
			t.Fatalf("structuredParseResult() error = %T (%v), want *FileError", err, err)
		}
		if fe.Op != "size_check" {
			t.Errorf("FileError.Op = %q, want %q", fe.Op, "size_check")
		}
		if !errors.Is(err, ErrLineTooLong) {
			t.Errorf("errors.Is(err, ErrLineTooLong) = false, err = %v", err)
		}
	})

	t.Run("key exceeding MaxKeyLength is rejected", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxKeyLength = 4
		c := &structuredParserConfig{config: cfg, auditor: &mockFullAuditLogger{}}

		_, err := c.structuredParseResult(strings.NewReader(`{}`), "f.json", "JSON",
			func([]byte) (map[string]string, error) { return map[string]string{"TOOLONGKEY": "v"}, nil })
		var ve *ValidationError
		if !errors.As(err, &ve) || ve.Rule != "max_length" {
			t.Errorf("structuredParseResult() error = %v, want ValidationError rule max_length", err)
		}
	})

	t.Run("audit enabled logs parse duration on success", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.AuditEnabled = true
		factory := cfg.buildComponentFactory()
		defer func() { _ = factory.Close() }() // best-effort cleanup
		auditor := &mockFullAuditLogger{}
		c := &structuredParserConfig{config: cfg, validator: factory.Validator(), auditor: auditor}

		result, err := c.structuredParseResult(strings.NewReader(`{"K":"v"}`), "f.json", "JSON",
			func(data []byte) (map[string]string, error) { return map[string]string{"K": "v"}, nil })
		if err != nil {
			t.Fatalf("structuredParseResult() error = %v", err)
		}
		if result["K"] != "v" {
			t.Errorf("result[K] = %q, want %q", result["K"], "v")
		}
		found := false
		for _, entry := range auditor.logs {
			if entry == "LogWithDuration" {
				found = true
			}
		}
		if !found {
			t.Errorf("audit log entries = %v, want a LogWithDuration entry", auditor.logs)
		}
	})
}

// partialReader yields the given bytes once, then fails with a custom error.
type partialReader struct {
	data []byte
	err  error
	done bool
}

func (r *partialReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	n := copy(p, r.data)
	return n, r.err
}

// TestStructuredParseErrorPathClearsPooledBuffer verifies end to end that a
// failing structured parse leaves no raw file contents in the reader buffer
// pool: after the error, the next pooled buffer contains only zeroes.
func TestStructuredParseErrorPathClearsPooledBuffer(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxFileSize = 32
	cfg.MaxLineLength = 1024

	// Content longer than MaxFileSize so the read fails mid-file with
	// ErrFileTooLarge after ~32 bytes of secret-bearing content.
	oversized := []byte("PASSWORD=supersecret-payload-that-exceeds-the-limit")
	c := &structuredParserConfig{
		config:  cfg,
		auditor: &mockFullAuditLogger{},
	}
	flattenStub := func([]byte) (map[string]string, error) { return nil, nil }

	if _, err := c.structuredParseResult(bytes.NewReader(oversized), "test.json", "JSON", flattenStub); err == nil {
		t.Fatal("expected ErrFileTooLarge from oversized input")
	}

	// The buffer just returned to the pool must be fully zeroed.
	next := getReaderBuffer()
	for i, b := range *next {
		if b != 0 {
			t.Fatalf("pooled buffer dirty at byte %d after read error; raw file contents would persist in the pool", i)
		}
	}
}

// TestStructuredParser_MaxKeyLengthBoundary pins the e2e MaxKeyLength check in
// validateResult at its exact boundary: the comparison is
// len(key) > MaxKeyLength (strict), so a flattened key of exactly
// DefaultMaxKeyLength (128) bytes loads and one byte more is rejected with a
// key/max_length ValidationError. Existing coverage sat far from the boundary
// (an 89-char key and a unit row with the cap shrunk to 4).
func TestStructuredParser_MaxKeyLengthBoundary(t *testing.T) {
	tests := []struct {
		name    string
		keyLen  int
		wantErr bool
	}{
		{name: "key of exactly MaxKeyLength bytes loads", keyLen: DefaultMaxKeyLength, wantErr: false},
		{name: "key one byte beyond MaxKeyLength is rejected", keyLen: DefaultMaxKeyLength + 1, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := strings.Repeat("A", tt.keyLen)
			fs := newTestFileSystem()
			fs.files["keylen.json"] = `{"` + key + `": "v"}`

			cfg := DefaultConfig()
			cfg.FileSystem = fs
			cfg.Filenames = nil
			loader, err := New(cfg)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			defer func() { _ = loader.Close() }()

			err = loader.LoadFiles("keylen.json")
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("LoadFiles() error = %v, want nil", err)
				}
				if got := loader.GetString(key); got != "v" {
					t.Errorf("GetString(%d-byte key) = %q, want %q", tt.keyLen, got, "v")
				}
				return
			}
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.Field != "key" || ve.Rule != "max_length" {
				t.Errorf("LoadFiles() error = %v, want ValidationError{Field: %q, Rule: %q}", err, "key", "max_length")
			}
		})
	}
}

// ============================================================================
// UnmarshalMapWithConfig / UnmarshalStructWithConfig (D-005 Phase 2)
//
// These tests pin the config-driven one-shot parsing contract: the same
// semantics a Loader built from the same Config applies to a single file —
// duplicate-key policy, limits, expansion, format options, and the prefix
// filter — plus the zero-value and ErrInvalidConfig contract shared with New.
// ============================================================================

func TestUnmarshalMapWithConfig_ZeroConfigUsesDefaults(t *testing.T) {
	const doc = `{"server": {"port": 8080}}`

	// A fully zero Config is DefaultConfig(): JSON numbers flatten to strings.
	m, err := UnmarshalMapWithConfig(Config{}, doc, FormatJSON)
	if err != nil {
		t.Fatalf("UnmarshalMapWithConfig(Config{}, …) error = %v", err)
	}
	if m["SERVER_PORT"] != "8080" {
		t.Errorf("SERVER_PORT = %q, want %q", m["SERVER_PORT"], "8080")
	}

	// FormatAuto is detected from the data, as in UnmarshalMap.
	m, err = UnmarshalMapWithConfig(Config{}, doc, FormatAuto)
	if err != nil {
		t.Fatalf("UnmarshalMapWithConfig(FormatAuto) error = %v", err)
	}
	if m["SERVER_PORT"] != "8080" {
		t.Errorf("FormatAuto SERVER_PORT = %q, want %q", m["SERVER_PORT"], "8080")
	}
}

// TestUnmarshalMapWithConfig_DuplicateKeyPolicy keeps one row per format for
// each contract unique to this entry point: a zero-value Config keeps each
// format's historical default policy (Inherit), and an explicit policy is
// transmitted through the same parser pipeline a Loader uses. The full policy
// matrix (Inherit × OverwriteExisting, FirstWins, LastWins, JSON FirstWins
// rejection, flat-key collisions) lives in duplicate_key_test.go via the
// loader path.
func TestUnmarshalMapWithConfig_DuplicateKeyPolicy(t *testing.T) {
	tests := []struct {
		name      string
		zeroCfg   bool // true: Config{} (→ DefaultConfig); false: DefaultConfig + policy
		policy    DuplicateKeyPolicy
		format    FileFormat
		doc       string
		wantValue string
		wantErr   error
	}{
		// Inherit keeps the .env historical behavior: first wins while
		// OverwriteExisting is false (DefaultConfig keeps it false).
		{name: "env zero-value config keeps first-wins default", zeroCfg: true, format: FormatEnv, doc: "A=1\nA=2\n", wantValue: "1"},
		// Inherit keeps YAML's historical behavior: last occurrence wins.
		{name: "yaml zero-value config keeps last-wins default", zeroCfg: true, format: FormatYAML, doc: "a: 1\na: 2\n", wantValue: "2"},
		// Inherit keeps the JSON behavior: last occurrence wins (encoding/json).
		{name: "json zero-value config keeps last-wins default", zeroCfg: true, format: FormatJSON, doc: `{"a": 1, "a": 2}`, wantValue: "2"},
		{name: "env policy transmitted: error", policy: DuplicateKeyError, format: FormatEnv, doc: "A=1\nA=2\n", wantErr: ErrDuplicateKey},
		{name: "yaml policy transmitted: error", policy: DuplicateKeyError, format: FormatYAML, doc: "a: 1\na: 2\n", wantErr: ErrDuplicateKey},
		{name: "json policy transmitted: error", policy: DuplicateKeyError, format: FormatJSON, doc: `{"a": 1, "a": 2}`, wantErr: ErrDuplicateKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if tt.zeroCfg {
				cfg = Config{}
			} else {
				cfg.DuplicateKeyPolicy = tt.policy
			}

			m, err := UnmarshalMapWithConfig(cfg, tt.doc, tt.format)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want errors.Is(%v)", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("error = %v", err)
			}
			if m["A"] != tt.wantValue {
				t.Errorf("A = %q, want %q", m["A"], tt.wantValue)
			}
		})
	}
}

func TestUnmarshalMapWithConfig_Limits(t *testing.T) {
	t.Run("max variables", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxVariables = 2
		_, err := UnmarshalMapWithConfig(cfg, "A=1\nB=2\nC=3\n")
		if err == nil {
			t.Fatal("error = nil, want max-variables error")
		}
		if !errors.Is(err, ErrMaxVariables) {
			t.Errorf("error = %v, want errors.Is(ErrMaxVariables)", err)
		}
	})

	t.Run("max line length", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.MaxLineLength = 8
		_, err := UnmarshalMapWithConfig(cfg, "AAAAAAAAAA=1")
		if err == nil {
			t.Fatal("error = nil, want line-too-long error")
		}
		if !errors.Is(err, ErrLineTooLong) {
			t.Errorf("error = %v, want errors.Is(ErrLineTooLong)", err)
		}
	})
}

func TestUnmarshalMapWithConfig_InvalidConfig(t *testing.T) {
	// Partially-set Config is NOT auto-completed: unset limits stay zero and
	// Validate rejects them — the same contract New enforces.
	cfg := Config{}
	cfg.MaxFileSize = 8 << 20

	_, err := UnmarshalMapWithConfig(cfg, "A=1")
	if err == nil {
		t.Fatal("error = nil, want ErrInvalidConfig")
	}
	if !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("error = %v, want errors.Is(ErrInvalidConfig)", err)
	}

	// The struct variant surfaces the same error.
	if err := UnmarshalStructWithConfig(cfg, "A=1", &struct {
		A string `env:"A"`
	}{}); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("UnmarshalStructWithConfig error = %v, want errors.Is(ErrInvalidConfig)", err)
	}
}

func TestUnmarshalMapWithConfig_Expansion(t *testing.T) {
	const doc = "A=1\nB=${A}\n"

	// DefaultConfig expands ${A} from the parsed document.
	m, err := UnmarshalMapWithConfig(Config{}, doc)
	if err != nil {
		t.Fatalf("default error = %v", err)
	}
	if m["B"] != "1" {
		t.Errorf("expanded B = %q, want %q", m["B"], "1")
	}

	// ExpandVariables=false keeps the literal reference.
	cfg := DefaultConfig()
	cfg.ExpandVariables = false
	m, err = UnmarshalMapWithConfig(cfg, doc)
	if err != nil {
		t.Fatalf("no-expand error = %v", err)
	}
	if m["B"] != "${A}" {
		t.Errorf("literal B = %q, want %q", m["B"], "${A}")
	}
}

func TestUnmarshalMapWithConfig_NumberRendering(t *testing.T) {
	t.Run("json canonical vs default float formatting", func(t *testing.T) {
		const doc = `{"n": 1e21}`

		// DefaultConfig renders canonical decimal strings.
		m, err := UnmarshalMapWithConfig(Config{}, doc, FormatJSON)
		if err != nil {
			t.Fatalf("default error = %v", err)
		}
		if m["N"] != "1000000000000000000000" {
			t.Errorf("default N = %q, want %q", m["N"], "1000000000000000000000")
		}

		// Opting out switches to fmt %v rendering; numbers are never rejected.
		cfg := DefaultConfig()
		cfg.JSONNumberAsString = false
		m, err = UnmarshalMapWithConfig(cfg, doc, FormatJSON)
		if err != nil {
			t.Fatalf("NumberAsString=false error = %v", err)
		}
		if m["N"] != "1e+21" {
			t.Errorf("NumberAsString=false N = %q, want %q", m["N"], "1e+21")
		}
	})

	t.Run("yaml canonical vs verbatim scalars", func(t *testing.T) {
		const doc = "a: 007\n"

		m, err := UnmarshalMapWithConfig(Config{}, doc, FormatYAML)
		if err != nil {
			t.Fatalf("default error = %v", err)
		}
		if m["A"] != "7" {
			t.Errorf("default A = %q, want %q", m["A"], "7")
		}

		cfg := DefaultConfig()
		cfg.YAMLNumberAsString = false
		m, err = UnmarshalMapWithConfig(cfg, doc, FormatYAML)
		if err != nil {
			t.Fatalf("NumberAsString=false error = %v", err)
		}
		if m["A"] != "007" {
			t.Errorf("NumberAsString=false A = %q, want %q", m["A"], "007")
		}
	})
}

func TestUnmarshalStructWithConfig(t *testing.T) {
	type serverConfig struct {
		Host string `env:"SERVER_HOST"`
		Port int    `env:"SERVER_PORT"`
	}

	cfg := DefaultConfig()
	cfg.DuplicateKeyPolicy = DuplicateKeyError

	var sc serverConfig
	if err := UnmarshalStructWithConfig(cfg, "SERVER_HOST=localhost\nSERVER_PORT=8080", &sc); err != nil {
		t.Fatalf("error = %v", err)
	}
	if sc.Host != "localhost" || sc.Port != 8080 {
		t.Errorf("got {%q %d}, want {localhost 8080}", sc.Host, sc.Port)
	}

	// The duplicate-key policy propagates through the struct variant.
	err := UnmarshalStructWithConfig(cfg, "SERVER_HOST=a\nSERVER_HOST=b", &sc)
	if err == nil {
		t.Fatal("error = nil, want duplicate-key error")
	}
	if !errors.Is(err, ErrDuplicateKey) {
		t.Errorf("error = %v, want errors.Is(ErrDuplicateKey)", err)
	}
}

// TestUnmarshalMapWithConfig_Boundaries pins the contract edges unique to the
// config-driven one-shot path: RequiredKeys enforcement, the MaxKeyLength
// key rule, format selection (unknown value, auto-detection fallback), and
// the Prefix filter in both spellings (per-format empty-input rows live in
// utils_test.go's TestUnmarshalMap, which drives the identical
// UnmarshalMap → UnmarshalMapWithConfig(DefaultConfig(), …) pipeline).
func TestUnmarshalMapWithConfig_Boundaries(t *testing.T) {
	tests := []struct {
		name    string
		cfgFn   func() Config
		doc     string
		format  FileFormat
		wantErr error // nil: the call must succeed and check must pass
		check   func(t *testing.T, m map[string]string)
	}{
		{
			// validateRequiredKeys runs after parsing in both the .env and
			// the structured parsers.
			name: "required keys missing returns ErrMissingRequired (env)",
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.RequiredKeys = []string{"NEEDED"}
				return cfg
			},
			doc: "A=1\n", format: FormatEnv,
			wantErr: ErrMissingRequired,
		},
		{
			name: "required keys missing returns ErrMissingRequired (yaml)",
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.RequiredKeys = []string{"NEEDED"}
				return cfg
			},
			doc: "a: 1\n", format: FormatYAML,
			wantErr: ErrMissingRequired,
		},
		{
			name: "required keys present succeeds",
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.RequiredKeys = []string{"A"}
				return cfg
			},
			doc: "a: 1\n", format: FormatYAML,
			check: func(t *testing.T, m map[string]string) {
				if m["A"] != "1" {
					t.Errorf("A = %q, want %q", m["A"], "1")
				}
			},
		},
		{
			// The .env parser rejects the key (rule max_length), matching
			// ErrInvalidKey via errors.Is.
			name: "key longer than MaxKeyLength errors (env)",
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.MaxKeyLength = 8
				return cfg
			},
			doc: "TOO_LONG_KEY=1\n", format: FormatEnv,
			wantErr: ErrInvalidKey,
		},
		{
			// Structured formats enforce the same limit in validateResult
			// (structured_parser.go).
			name: "key longer than MaxKeyLength errors (json)",
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.MaxKeyLength = 8
				return cfg
			},
			doc: `{"TOO_LONG_KEY": 1}`, format: FormatJSON,
			wantErr: ErrInvalidKey,
		},
		{
			// Mirror of LoadFiles: an unknown format value falls back to the
			// .env parser instead of erroring.
			name:  "unknown format value falls back to the env parser",
			cfgFn: DefaultConfig,
			doc:   "A=1\n", format: FileFormat(99),
			check: func(t *testing.T, m map[string]string) {
				if m["A"] != "1" {
					t.Errorf("A = %q, want %q", m["A"], "1")
				}
			},
		},
		{
			// FormatAuto detects from the data: non-JSON/YAML data lands on
			// the .env parser.
			name:  "FormatAuto with dotenv data uses the env parser",
			cfgFn: DefaultConfig,
			doc:   "A=1\nB=two\n", format: FormatAuto,
			check: func(t *testing.T, m map[string]string) {
				if m["A"] != "1" || m["B"] != "two" {
					t.Errorf("m = {A:%q, B:%q}, want {A:%q, B:%q}", m["A"], m["B"], "1", "two")
				}
			},
		},
		{
			// The prefix is uppercased and compared case-insensitively
			// (utils.go, same rule as file loading): a lowercase "app_"
			// prefix keeps APP_X and filters OTHER.
			name: "prefix matches case-insensitively",
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.Prefix = "app_"
				return cfg
			},
			doc: "APP_X=1\nOTHER=2\n", format: FormatEnv,
			check: func(t *testing.T, m map[string]string) {
				if _, ok := m["OTHER"]; ok {
					t.Error("OTHER kept, want filtered out by Prefix")
				}
				if len(m) != 1 || m["APP_X"] != "1" {
					t.Errorf("m = %v, want only {APP_X:1}", m)
				}
			},
		},
		{
			// The canonical uppercase spelling behaves identically (folded in
			// from the former standalone Prefix test).
			name: "prefix filters non-matching keys (uppercase spelling)",
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.Prefix = "APP_"
				return cfg
			},
			doc: "APP_X=1\nOTHER=2\n", format: FormatEnv,
			check: func(t *testing.T, m map[string]string) {
				if _, ok := m["OTHER"]; ok {
					t.Error("OTHER kept, want filtered out by Prefix")
				}
				if m["APP_X"] != "1" {
					t.Errorf("APP_X = %q, want %q", m["APP_X"], "1")
				}
				if len(m) != 1 {
					t.Errorf("len(m) = %d, want 1", len(m))
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := UnmarshalMapWithConfig(tt.cfgFn(), tt.doc, tt.format)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want errors.Is(%v)", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("error = %v", err)
			}
			tt.check(t, m)
		})
	}
}

// TestUnmarshalStructWithConfig_TargetValidation pins the target-shape rules
// the struct variant inherits from UnmarshalInto: nil, non-pointer, and
// pointer-to-non-struct targets are rejected instead of panicking.
func TestUnmarshalStructWithConfig_TargetValidation(t *testing.T) {
	cfg := DefaultConfig()
	type configStruct struct {
		Key string `env:"KEY"`
	}

	tests := []struct {
		name   string
		target any
	}{
		{"nil target", nil},
		{"non-pointer target", configStruct{}},
		{"pointer to non-struct", new(string)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := UnmarshalStructWithConfig(cfg, "KEY=value", tt.target); err == nil {
				t.Errorf("UnmarshalStructWithConfig(%s) error = nil, want error", tt.name)
			}
		})
	}
}

// ============================================================================
// Multi-document API and subset hardening
// ============================================================================

// TestUnmarshalYAMLDocuments pins document counting and content across the
// separator shapes: plain '---' separators, leading separators, '...'
// terminators, adjacent separators (empty documents are skipped), and the
// empty stream.
func TestUnmarshalYAMLDocuments(t *testing.T) {
	tests := []struct {
		name      string
		stream    string
		wantCount int
		check     func(t *testing.T, docs []map[string]string)
	}{
		{
			name:      "two documents",
			stream:    "a: 1\n---\nb:\n  c: 2\n",
			wantCount: 2,
			check: func(t *testing.T, docs []map[string]string) {
				if docs[0]["A"] != "1" {
					t.Errorf("docs[0] = %v, want A=1", docs[0])
				}
				if docs[1]["B_C"] != "2" {
					t.Errorf("docs[1] = %v, want B_C=2", docs[1])
				}
			},
		},
		{
			name:      "leading separator, terminators, and adjacent separators",
			stream:    "---\na: 1\n...\n---\nb: 2\n...\n---\n---\nc: 3\n",
			wantCount: 3,
			check: func(t *testing.T, docs []map[string]string) {
				for i, want := range []string{"A", "B", "C"} {
					if _, ok := docs[i][want]; !ok {
						t.Errorf("docs[%d] = %v, want key %q", i, docs[i], want)
					}
				}
			},
		},
		{
			name:      "empty stream yields zero documents",
			stream:    "",
			wantCount: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			docs, err := UnmarshalYAMLDocuments(tt.stream)
			if err != nil {
				t.Fatalf("UnmarshalYAMLDocuments() error = %v", err)
			}
			if len(docs) != tt.wantCount {
				t.Fatalf("document count = %d, want %d", len(docs), tt.wantCount)
			}
			if tt.check != nil {
				tt.check(t, docs)
			}
		})
	}
}

// TestUnmarshalYAMLDocuments_PerDocumentValidation pins that validation runs
// per document: a key the loader's key pattern rejects fails the whole call
// even in a later document, and RequiredKeys are enforced per document.
func TestUnmarshalYAMLDocuments_PerDocumentValidation(t *testing.T) {
	tests := []struct {
		name    string
		stream  string
		wantErr bool
	}{
		{"invalid key in document 2 fails the call", "A: 1\n---\n1: bad\n", true},
		{"document 2 missing required key fails", "A: 1\n---\nB: 2\n", true},
		{"all documents satisfy required keys", "A: 1\n---\nA: 2\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.RequiredKeys = []string{"A"}
			_, err := UnmarshalYAMLDocumentsWithConfig(cfg, tt.stream)
			if tt.wantErr && err == nil {
				t.Error("UnmarshalYAMLDocumentsWithConfig() = nil error, want error")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("UnmarshalYAMLDocumentsWithConfig() error = %v", err)
			}
		})
	}
}

// TestUnmarshalYAMLDocuments_ConfigValidation pins the with-config entry's
// rejected configuration shape: an out-of-range limit (JSONMaxDepth outside
// the documented 1..100 range) is loud, never defaulted silently.
func TestUnmarshalYAMLDocuments_ConfigValidation(t *testing.T) {
	invalid := DefaultConfig()
	invalid.JSONMaxDepth = 101 // out of the documented 1..100 range
	if _, err := UnmarshalYAMLDocumentsWithConfig(invalid, "a: 1\n"); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("invalid config: error = %v, want ErrInvalidConfig", err)
	}
}

func TestUnmarshalYAMLDocuments_DuplicateKeyPolicy(t *testing.T) {
	cfg := DefaultConfig()
	cfg.DuplicateKeyPolicy = DuplicateKeyError
	_, err := UnmarshalYAMLDocumentsWithConfig(cfg, "a: 1\na: 2\n")
	if !errors.Is(err, ErrDuplicateKey) {
		t.Errorf("error = %v, want ErrDuplicateKey via errors.Is", err)
	}
}

func TestUnmarshalYAMLDocuments_PrefixFilter(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Prefix = "APP"
	docs, err := UnmarshalYAMLDocumentsWithConfig(cfg, "app_x: 1\nother: 2\n---\napp_y: 3\n")
	if err != nil {
		t.Fatalf("UnmarshalYAMLDocumentsWithConfig() error = %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("document count = %d, want 2", len(docs))
	}
	if v, ok := docs[0]["APP_X"]; !ok || v != "1" {
		t.Errorf("docs[0] = %v, want APP_X=1 only", docs[0])
	}
	if v, ok := docs[1]["APP_Y"]; !ok || v != "3" {
		t.Errorf("docs[1] = %v, want APP_Y=3 only", docs[1])
	}
}

// TestUnmarshalMap_YAMLSubsetRejections pins the loud rejection of YAML
// features the parser does not implement. Each of these previously either
// corrupted data silently (markers stored verbatim in values) or dropped the
// document tail without any error.
func TestUnmarshalMap_YAMLSubsetRejections(t *testing.T) {
	inputs := []string{
		"defaults: &d\n  host: x\n",         // anchor value
		"a: *ref\n",                         // alias value
		"n: !!str 12\n",                     // tag value
		"defaults: d\n  host: x\nlast: v\n", // scalar value followed by an indented line: tail was silently dropped
		"a: \"x\"\n  b: 1\n",                // quoted scalar followed by an indented line
		"list:\n  - a\n    b: 1\n",          // scalar sequence item followed by a deeper mapping line
	}
	for _, input := range inputs {
		m, err := UnmarshalMap(input, FormatYAML)
		if err == nil {
			t.Errorf("UnmarshalMap(%q) = %v, nil error; want rejection", input, m)
		}
	}
}

func TestUnmarshalMap_YAMLDocEndAccepted(t *testing.T) {
	m, err := UnmarshalMap("a: 1\n...\n", FormatYAML)
	if err != nil {
		t.Fatalf("UnmarshalMap() error = %v", err)
	}
	if m["A"] != "1" {
		t.Errorf("m = %v, want A=1", m)
	}
}

func TestUnmarshalMap_YAMLZeroIndentSequence(t *testing.T) {
	m, err := UnmarshalMap("list:\n- a\n- b\n", FormatYAML)
	if err != nil {
		t.Fatalf("zero-indent sequence: UnmarshalMap() error = %v", err)
	}
	if m["LIST_0"] != "a" || m["LIST_1"] != "b" {
		t.Errorf("m = %v, want LIST_0=a LIST_1=b", m)
	}

	m, err = UnmarshalMap("outer:\n  m:\n  - a\n  - b\n", FormatYAML)
	if err != nil {
		t.Fatalf("same-indent sequence under a nested key: UnmarshalMap() error = %v", err)
	}
	if m["OUTER_M_0"] != "a" || m["OUTER_M_1"] != "b" {
		t.Errorf("m = %v, want OUTER_M_0=a OUTER_M_1=b", m)
	}
}

func TestUnmarshalMap_YAMLUnicodeEscapes(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"BMP code point", "s: \"caf\\u00e9\"\n", "café"},
		{"surrogate pair", "s: \"\\uD83D\\uDE00\"\n", "\U0001F600"},
		{"eight-digit escape", "s: \"\\U0001F600\"\n", "\U0001F600"},
		{"bad hex stays verbatim", "s: \"caf\\u00zz\"\n", `caf\u00zz`},
		{"windows path stays verbatim", "s: \"C:\\Users\\x\"\n", `C:\Users\x`},
		{"x escape stays verbatim", "s: \"A\\x41\"\n", `A\x41`},
	}
	for _, tt := range tests {
		m, err := UnmarshalMap(tt.input, FormatYAML)
		if err != nil {
			t.Errorf("%s: UnmarshalMap() error = %v", tt.name, err)
			continue
		}
		if got := m["S"]; got != tt.want {
			t.Errorf("%s: S = %q, want %q", tt.name, got, tt.want)
		}
	}

	if _, err := UnmarshalMap("s: \"\\u0000\"\n", FormatYAML); err == nil {
		t.Error("\\u0000: UnmarshalMap() = nil error, want null-byte rejection")
	}
}

// nopParser drives TestUnmarshalYAMLDocuments_WrappedParserKeepsMultiDoc.
type nopParser struct{}

func (nopParser) Parse(_ io.Reader, _ string) (map[string]string, error) {
	return map[string]string{"NOP": "1"}, nil
}

// TestUnmarshalYAMLDocuments_WrappedParserKeepsMultiDoc pins capability
// preservation under the SEC-003 panic-containment wrapper: once ANY custom
// parser is registered, createParsers wraps every parser in
// recoveringParser, and the multi-document probe must still reach the
// built-in YAML parser's ParseAll through the wrapper instead of falling
// back to the single-document path (which would reject the stream).
func TestUnmarshalYAMLDocuments_WrappedParserKeepsMultiDoc(t *testing.T) {
	// ForceRegisterParser, not RegisterParser: the registration is
	// process-global with no unregister API, so a plain RegisterParser made
	// `go test -count=N` fail on the second run ("parser already
	// registered"). Force keeps the test re-runnable; the capability being
	// pinned (wrapping under the panic-containment layer) is identical.
	//
	// FileFormat(98), not 99: the unknown-format fallback probe in
	// TestUnmarshalMapWithConfig_Boundaries uses 99 as its sentinel, and a
	// stale registration of 99 from an earlier -count pass redirected that
	// probe to nopParser. A distinct number keeps the two tests isolated.
	err := ForceRegisterParser(FileFormat(98), func(_ Config, _ *ComponentFactory) (EnvParser, error) {
		return nopParser{}, nil
	})
	if err != nil {
		t.Fatalf("ForceRegisterParser() error = %v", err)
	}

	docs, err := UnmarshalYAMLDocuments("a: 1\n---\nb: 2\n")
	if err != nil {
		t.Fatalf("UnmarshalYAMLDocuments() through the wrapped parser: error = %v", err)
	}
	if len(docs) != 2 || docs[0]["A"] != "1" || docs[1]["B"] != "2" {
		t.Errorf("docs = %v, want two documents A=1 and B=2", docs)
	}
}

// ============================================================================
// Cookie-style values under dotted keys
// ============================================================================

// reviewCookieValue is the exact value from the review request: an AP-style
// cookie whose g_state attribute embeds a compact JSON object with nested
// braces, quoted strings, and base64ish content ('+', '/').
const reviewCookieValue = `Code=scivqvknmzlrlloi; Visitor=scivqvknmzlrlloi; g_state={"i_l":0,"i_ll":1792316390803,"i_b":"hMB/iUY+3xgSvikIIEagFJMc6bpqxlrur7jBExbCKg4","i_e":{"enable_itp_optimization":24},"i_et":1792316390803,"i_t":1792402790803}`

const reviewCookieYAML = "apnews.com: " + reviewCookieValue + "\n"

// TestYAMLCookieValueRoundTrip groups the cookie fixture's three surfaces:
// the value (containing '=', ';', spaces, '+', '/', embedded double quotes
// and inline JSON regions) must parse whole under a dotted key, resolve via
// Loader.Lookup in both spellings, and survive Marshal re-quoting losslessly
// (the simplified shape is pinned by TestSEC06_MarshalOutputIsLoadable).
func TestYAMLCookieValueRoundTrip(t *testing.T) {
	t.Run("unmarshal keeps cookie value whole under dotted key", func(t *testing.T) {
		m, err := UnmarshalMap(reviewCookieYAML, FormatYAML)
		if err != nil {
			t.Fatalf("UnmarshalMap error: %v", err)
		}
		if len(m) != 1 {
			t.Errorf("want exactly 1 entry, got %d: %v", len(m), m)
		}
		if got := m["APNEWS.COM"]; got != reviewCookieValue {
			t.Errorf("value round-trip mismatch:\n got: %.60q...\nwant: %.60q...", got, reviewCookieValue)
		}
	})

	t.Run("loader lookup resolves literal and lowercase keys", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(reviewCookieYAML), 0o600); err != nil {
			t.Fatal(err)
		}

		oldWd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(dir); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chdir(oldWd) }() // best-effort restore

		cfg := DefaultConfig()
		cfg.Filenames = []string{"config.yaml"}
		loader, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		defer func() { _ = loader.Close() }() // best-effort cleanup

		// The literal dotted key and its lowercase spelling both resolve.
		for _, key := range []string{"APNEWS.COM", "apnews.com"} {
			if v, ok := loader.Lookup(key); !ok || v != reviewCookieValue {
				t.Errorf("Lookup(%q) = (%t, %.60q...)", key, ok, v)
			}
		}
	})

	t.Run("marshal requotes for a lossless reload", func(t *testing.T) {
		out, err := Marshal(map[string]string{"apnews.com": reviewCookieValue}, FormatYAML)
		if err != nil {
			t.Fatalf("Marshal error: %v", err)
		}
		back, err := UnmarshalMap(out, FormatYAML)
		if err != nil {
			t.Fatalf("re-parse of Marshal output failed: %v\noutput:\n%s", err, out)
		}
		if got := back["APNEWS.COM"]; got != reviewCookieValue {
			t.Errorf("Marshal round-trip mismatch:\n got: %.60q...\nwant: %.60q...\nmarshaled:\n%s", got, reviewCookieValue, out)
		}
	})
}

// ============================================================================
// Tag chain (env → yaml → json → field name)
// ============================================================================

type tierBTagStruct struct {
	Host string `yaml:"host_name"`
	Port int    `json:"port_number"`
	Name string `env:"REAL_NAME" yaml:"ignored_name"`
}

// TestStructTagChain groups the env → yaml → json tag-chain pins: tag
// precedence on unmarshal, tag names verbatim on marshal, "-" skip markers,
// ,inline merging, and ,omitempty on marshal.
func TestStructTagChain(t *testing.T) {
	t.Run("unmarshal tag precedence env wins over yaml", func(t *testing.T) {
		var s tierBTagStruct
		err := UnmarshalStruct("host_name: from-yaml\nport_number: 8080\nREAL_NAME: env-wins\nignored_name: nope\n", &s, FormatYAML)
		if err != nil {
			t.Fatalf("UnmarshalStruct() error = %v", err)
		}
		if s.Host != "from-yaml" {
			t.Errorf("yaml tag: Host = %q, want from-yaml", s.Host)
		}
		if s.Port != 8080 {
			t.Errorf("json tag: Port = %d, want 8080", s.Port)
		}
		if s.Name != "env-wins" {
			t.Errorf("env precedence: Name = %q, want env-wins", s.Name)
		}
	})

	t.Run("marshal uses tag names verbatim", func(t *testing.T) {
		m, err := MarshalStruct(tierBTagStruct{Host: "h", Port: 1, Name: "n"})
		if err != nil {
			t.Fatalf("MarshalStruct() error = %v", err)
		}
		// Tag names are keys verbatim (env tags use the same rule); the lookup
		// layer resolves case-insensitively on the way back in.
		if m["host_name"] != "h" {
			t.Errorf("yaml tag: host_name = %q, want h (map: %v)", m["host_name"], m)
		}
		if m["port_number"] != "1" {
			t.Errorf("json tag: port_number = %q, want 1", m["port_number"])
		}
		if m["REAL_NAME"] != "n" {
			t.Errorf("env tag: REAL_NAME = %q, want n", m["REAL_NAME"])
		}
	})

	t.Run("dash tags skip fields", func(t *testing.T) {
		type s struct {
			Hidden  string `yaml:"-"`
			Kept    string `env:"KEPT"`
			Hidden2 string `env:"-" yaml:"not_used"`
		}
		m, err := MarshalStruct(s{Hidden: "h", Kept: "k", Hidden2: "x"})
		if err != nil {
			t.Fatalf("MarshalStruct() error = %v", err)
		}
		if _, ok := m["HIDDEN"]; ok {
			t.Errorf("yaml \"-\" must skip: got %v", m)
		}
		if _, ok := m["NOT_USED"]; ok {
			t.Errorf("env \"-\" must skip: got %v", m)
		}
		if m["KEPT"] != "k" {
			t.Errorf("KEPT = %q, want k", m["KEPT"])
		}
	})

	t.Run("inline merges into parent key space", func(t *testing.T) {
		type inner struct {
			Host string `yaml:"host"`
		}
		type s struct {
			Inner inner  `yaml:",inline"`
			Outer string `env:"OUTER"`
		}
		m, err := MarshalStruct(s{Inner: inner{Host: "h"}, Outer: "o"})
		if err != nil {
			t.Fatalf("MarshalStruct() error = %v", err)
		}
		if m["host"] != "h" {
			t.Errorf("inline must merge into the parent key space: got %v", m)
		}
		if m["OUTER"] != "o" {
			t.Errorf("OUTER = %q, want o", m["OUTER"])
		}

		var back s
		if err := UnmarshalInto(map[string]string{"HOST": "h", "OUTER": "o"}, &back); err != nil {
			t.Fatalf("UnmarshalInto() error = %v", err)
		}
		if back.Inner.Host != "h" {
			t.Errorf("inline unmarshal: Inner.Host = %q, want h", back.Inner.Host)
		}
	})

	t.Run("omitempty drops zero values keeps non-zero", func(t *testing.T) {
		type s struct {
			Name string `yaml:"name"`
			Zero int    `yaml:"count,omitempty"`
			One  int    `yaml:"count2,omitempty"`
		}
		m, err := MarshalStruct(s{Name: "n"})
		if err != nil {
			t.Fatalf("MarshalStruct() error = %v", err)
		}
		if _, ok := m["count"]; ok {
			t.Errorf(",omitempty must drop zero values: got %v", m)
		}
		if m["name"] != "n" {
			t.Errorf("name = %q, want n", m["name"])
		}

		m, err = MarshalStruct(s{Name: "n", One: 1})
		if err != nil {
			t.Fatalf("MarshalStruct() error = %v", err)
		}
		if m["count2"] != "1" {
			t.Errorf("count2 = %q, want 1 (non-zero kept)", m["count2"])
		}
	})
}

// ============================================================================
// TypeError aggregation
// ============================================================================

func TestTypeErrorAggregation(t *testing.T) {
	type s struct {
		Age   int           `env:"AGE"`
		Ratio float64       `env:"RATIO"`
		Wait  time.Duration `env:"WAIT"`
		OK    string        `env:"OK"`
	}
	var out s
	err := UnmarshalInto(map[string]string{
		"AGE":   "not-a-number",
		"RATIO": "also-bad",
		"WAIT":  "not-a-duration",
		"OK":    "fine",
	}, &out)

	if !IsTypeError(err) {
		t.Fatalf("error = %v, want a *TypeError", err)
	}
	var te *TypeError
	_ = errors.As(err, &te)
	if len(te.Errors) != 3 {
		t.Fatalf("aggregated %d errors, want 3 (got: %v)", len(te.Errors), err)
	}
	// Every individual field error stays reachable via errors.As.
	var me *MarshalError
	if !errors.As(err, &me) {
		t.Error("errors.As(MarshalError) does not traverse the aggregate")
	}
	// Partial population: fields after the failures are still set.
	if out.OK != "fine" {
		t.Errorf("OK = %q, want \"fine\" (partial population)", out.OK)
	}
	// Single-failure rendering stays the bare field error.
	type s2 struct {
		Age int `env:"AGE"`
	}
	var one s2
	err = UnmarshalInto(map[string]string{"AGE": "bad"}, &one)
	if err == nil {
		t.Fatal("want an error")
	}
	if msg := err.Error(); strings.Contains(msg, "field errors:") {
		t.Errorf("single-failure message should not use the aggregate form: %q", msg)
	}
}

// ============================================================================
// Nested YAML marshal output + literal blocks
// ============================================================================

func TestMarshalYAMLNestedOutput(t *testing.T) {
	out, err := Marshal(map[string]string{
		"APP_NAME": "myapp",
		"DEBUG":    "true",
	}, FormatYAML)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	want := "APP:\n  NAME: myapp\nDEBUG: \"true\"\n"
	if out != want {
		t.Errorf("Marshal() =\n%q\nwant\n%q", out, want)
	}
}

func TestMarshalYAMLNestingFallbacks(t *testing.T) {
	// A scalar already occupying a path component keeps its place; the
	// longer key falls back to its flat spelling at the top level.
	out, err := Marshal(map[string]string{"A": "x", "A_B": "y"}, FormatYAML)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if out != "A: x\nA_B: y\n" {
		t.Errorf("conflict fallback: got\n%q", out)
	}

	// Empty underscore segments would nest under an empty mapping key, which
	// the reader rejects — such keys stay flat.
	for _, key := range []string{"A__B", "A_", "_A"} {
		out, err := Marshal(map[string]string{key: "v"}, FormatYAML)
		if err != nil {
			t.Fatalf("Marshal(%q) error = %v", key, err)
		}
		if out != key+": v\n" {
			t.Errorf("empty-segment key %q: got\n%q, want flat output", key, out)
		}
	}
}

// TestMarshalYAMLBlockStyle pins which values marshal as YAML literal blocks
// and which fall back to the quoted form: multiline blockable values use the
// block form, values that cannot round-trip as blocks (carriage returns,
// whitespace-only lines, pure newlines, single lines) keep the quoted form,
// which round-trips unconditionally.
func TestMarshalYAMLBlockStyle(t *testing.T) {
	tests := []struct {
		name        string
		value       string
		wantLiteral bool
	}{
		{"clip", "line1\nline2\n", true},
		{"strip", "line1\nline2", true},
		{"keep", "line1\n\n\n", true},
		{"interior blank", "a\n\nb\n", true},
		{"leading indent preserved", "  indented\nplain\n", true},
		{"hash line stays data", "# not a comment\nvalue\n", true},
		{"carriage return falls back", "a\r\nb", false},
		{"whitespace line falls back", "a\n \nb", false},
		{"pure newlines fall back", "\n\n", false},
		{"single line falls back", "plain", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := Marshal(map[string]string{"KEY": tt.value}, FormatYAML)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			if tt.wantLiteral && !strings.Contains(out, "KEY: |") {
				t.Errorf("expected a literal block, got\n%q", out)
			}
			if !tt.wantLiteral && strings.Contains(out, "KEY: |") {
				t.Errorf("value must not use a literal block, got\n%q", out)
			}
			back, err := UnmarshalMap(out, FormatYAML)
			if err != nil {
				t.Fatalf("re-parse error = %v (output:\n%s)", err, out)
			}
			if got := back["KEY"]; got != tt.value {
				t.Errorf("round trip changed the value:\ngot  %q\nwant %q\noutput:\n%s", got, tt.value, out)
			}
		})
	}
}

func TestMarshalYAMLComplexRoundTrip(t *testing.T) {
	original := map[string]string{
		"DATABASE_HOST": "localhost",
		"DATABASE_PORT": "5432",
		"LIST_0":        "a",
		"LIST_1":        "b",
		"PLAIN":         "hello world",
		"MULTI":         "one\ntwo\n",
		"APNEWS.COM":    "cookie=value",
		"A__B":          "flat-key",
		"MODE":          "null",
		"NUMBER":        "8080",
		"WEIRD_0":       "x",
		"WEIRD_2":       "sparse",
	}
	data, err := Marshal(original, FormatYAML)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	back, err := UnmarshalMap(data, FormatYAML)
	if err != nil {
		t.Fatalf("UnmarshalMap() error = %v (output:\n%s)", err, data)
	}
	if len(back) != len(original) {
		t.Fatalf("round trip lost keys: got %v, want %v (output:\n%s)", back, original, data)
	}
	for key, want := range original {
		if got := back[key]; got != want {
			t.Errorf("round trip changed %s: got %q, want %q (output:\n%s)", key, got, want, data)
		}
	}

	// A lowercase key survives as a VALUE (SEC-06) but its SPELLING is
	// uppercased by the structured flatteners — pre-existing semantics, worth
	// pinning now that the writer nests keys: "apnews.com" reloads as
	// APNEWS.COM.
	lower := map[string]string{"apnews.com": "cookie"}
	data, err = Marshal(lower, FormatYAML)
	if err != nil {
		t.Fatalf("Marshal(lowercase) error = %v", err)
	}
	back, err = UnmarshalMap(data, FormatYAML)
	if err != nil {
		t.Fatalf("UnmarshalMap(lowercase) error = %v (output:\n%s)", err, data)
	}
	if back["APNEWS.COM"] != "cookie" {
		t.Errorf("lowercase key round trip: got %v (output:\n%s)", back, data)
	}
}

// ============================================================================
// YAMLDecoder / YAMLEncoder
// ============================================================================

func TestYAMLDecoderDecodeLoop(t *testing.T) {
	dec, err := NewYAMLDecoder(strings.NewReader("a: 1\n---\nb:\n  c: 2\n...\n---\nd: 4\n"))
	if err != nil {
		t.Fatalf("NewYAMLDecoder() error = %v", err)
	}
	defer func() { _ = dec.Close() }()

	var docs []map[string]string
	for {
		doc, err := dec.Decode()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		docs = append(docs, doc)
	}
	if len(docs) != 3 || docs[0]["A"] != "1" || docs[1]["B_C"] != "2" || docs[2]["D"] != "4" {
		t.Fatalf("docs = %v", docs)
	}

	// The stream stays at EOF.
	if _, err := dec.Decode(); !errors.Is(err, io.EOF) {
		t.Errorf("Decode() after EOF = %v, want io.EOF", err)
	}
}

func TestYAMLDecoderDecodeInto(t *testing.T) {
	type doc struct {
		Host string `yaml:"host_name"`
		Port int    `yaml:"port"`
	}
	dec, err := NewYAMLDecoder(strings.NewReader("host_name: first\nport: 1\n---\nhost_name: second\nport: 2\n"))
	if err != nil {
		t.Fatalf("NewYAMLDecoder() error = %v", err)
	}
	defer func() { _ = dec.Close() }()

	var d doc
	if err := dec.DecodeInto(&d); err != nil {
		t.Fatalf("DecodeInto() error = %v", err)
	}
	if d.Host != "first" || d.Port != 1 {
		t.Errorf("first document: %+v", d)
	}
	if err := dec.DecodeInto(&d); err != nil {
		t.Fatalf("DecodeInto() #2 error = %v", err)
	}
	if d.Host != "second" || d.Port != 2 {
		t.Errorf("second document: %+v", d)
	}
	if err := dec.DecodeInto(&d); !errors.Is(err, io.EOF) {
		t.Errorf("DecodeInto() after end = %v, want io.EOF", err)
	}
}

func TestYAMLDecoderPrefixAndConfig(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Prefix = "APP"
	dec, err := NewYAMLDecoder(strings.NewReader("app_x: 1\nother: 2\n"), cfg)
	if err != nil {
		t.Fatalf("NewYAMLDecoder() error = %v", err)
	}
	defer func() { _ = dec.Close() }()
	doc, err := dec.Decode()
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	if len(doc) != 1 || doc["APP_X"] != "1" {
		t.Errorf("prefix filter: got %v", doc)
	}

	// More than one Config is rejected, mirroring New.
	if _, err := NewYAMLDecoder(strings.NewReader("a: 1\n"), DefaultConfig(), DefaultConfig()); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("two Configs: error = %v, want ErrInvalidConfig", err)
	}
}

// errReader fails every Read with err.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// TestYAMLDecoderConstructionErrors drives NewYAMLDecoder's error branches in
// one table: a failing reader (generic read failure), a size-limit violation
// (FileError size_check), a partially-set config (ErrInvalidConfig), and a
// document the lexer rejects during the eager tokenization.
func TestYAMLDecoderConstructionErrors(t *testing.T) {
	readErr := errors.New("reader boom")
	tests := []struct {
		name      string
		reader    io.Reader
		cfgFn     func() Config // nil: DefaultConfig
		wantErrIs error         // nil: any error satisfies the row
	}{
		{
			name:      "failing reader",
			reader:    errReader{readErr},
			wantErrIs: readErr,
		},
		{
			name:   "size-limit violation",
			reader: strings.NewReader("key: value-way-longer-than-8\n"),
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.MaxFileSize = 8
				return cfg
			},
		},
		{
			name:   "invalid config",
			reader: strings.NewReader("a: 1\n"),
			cfgFn: func() Config {
				cfg := DefaultConfig()
				cfg.JSONMaxDepth = 101 // out of the documented 1..100 range
				return cfg
			},
			wantErrIs: ErrInvalidConfig,
		},
		{
			name:   "lexer error at stream construction",
			reader: strings.NewReader("a: 'unterminated\n"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			if tt.cfgFn != nil {
				cfg = tt.cfgFn()
			}
			_, err := NewYAMLDecoder(tt.reader, cfg)
			if err == nil {
				t.Fatal("NewYAMLDecoder() error = nil, want error")
			}
			if tt.wantErrIs != nil && !errors.Is(err, tt.wantErrIs) {
				t.Errorf("NewYAMLDecoder() error = %v, want errors.Is(%v)", err, tt.wantErrIs)
			}
		})
	}
}

// TestYAMLDecoderPerDocumentErrors drives the decode-time error branches:
// per-document key validation failure and an invalid stream handed to
// DecodeInto (io.EOF surfaces there the same as in Decode).
func TestYAMLDecoderPerDocumentErrors(t *testing.T) {
	dec, err := NewYAMLDecoder(strings.NewReader("a: 1\n---\n1: bad\n"))
	if err != nil {
		t.Fatalf("NewYAMLDecoder() error = %v", err)
	}
	defer func() { _ = dec.Close() }()

	// Document 1 decodes fine; document 2's invalid key fails validation.
	if _, err := dec.Decode(); err != nil {
		t.Fatalf("Decode() #1 (valid document) error = %v", err)
	}
	if _, err := dec.Decode(); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("Decode() #2 (invalid key) = %v, want a validation error", err)
	}
	// The failed document is consumed; the stream now reports EOF.
	if _, err := dec.Decode(); !errors.Is(err, io.EOF) {
		t.Errorf("Decode() after failure = %v, want io.EOF", err)
	}
}

func TestYAMLEncoderRoundTrip(t *testing.T) {
	var b strings.Builder
	enc := NewYAMLEncoder(&b)
	if err := enc.Encode(map[string]string{"A": "1", "MULTI": "one\ntwo\n"}); err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	if err := enc.Encode(map[string]string{"B": "2"}); err != nil {
		t.Fatalf("Encode() #2 error = %v", err)
	}

	docs, err := UnmarshalYAMLDocuments(b.String())
	if err != nil {
		t.Fatalf("UnmarshalYAMLDocuments() error = %v (stream:\n%s)", err, b.String())
	}
	if len(docs) != 2 || docs[0]["A"] != "1" || docs[0]["MULTI"] != "one\ntwo\n" || docs[1]["B"] != "2" {
		t.Fatalf("round trip: docs = %v (stream:\n%s)", docs, b.String())
	}
}

func TestYAMLEncoderRejectsBadKeys(t *testing.T) {
	var b strings.Builder
	enc := NewYAMLEncoder(&b)
	if err := enc.Encode(map[string]string{"bad key!": "v"}); err == nil {
		t.Error("Encode() with an unloadable key = nil error, want *MarshalError")
	}
	if b.Len() != 0 {
		t.Errorf("failed Encode must not write partial output, got %q", b.String())
	}
}

// errWriter fails every Write.
type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("writer boom") }

// countDownWriter succeeds for the first n Write calls, then fails: the
// encoder's document separator for the SECOND document is a separate Write,
// so n=1 lets document one through and fails exactly at the separator.
type countDownWriter struct{ n int }

func (w *countDownWriter) Write(p []byte) (int, error) {
	if w.n <= 0 {
		return 0, errors.New("write boom")
	}
	w.n--
	return len(p), nil
}

// TestYAMLEncoderInputErrors drives Encode's error branches in one table: an
// unsupported input type (toMap → MarshalStruct error), a nil map (the
// documented "data cannot be nil" validation), a failing writer, and the
// separator write for the SECOND document (the "---\n" emitted before every
// document after the first is a distinct Write whose failure must surface
// from Encode — the other rows only ever fail the FIRST write).
func TestYAMLEncoderInputErrors(t *testing.T) {
	t.Run("unsupported input type", func(t *testing.T) {
		enc := NewYAMLEncoder(&strings.Builder{})
		if err := enc.Encode(123); err == nil {
			t.Error("Encode(123) = nil error, want a toMap conversion error")
		}
	})

	t.Run("nil map", func(t *testing.T) {
		enc := NewYAMLEncoder(&strings.Builder{})
		if err := enc.Encode(map[string]string(nil)); err == nil {
			t.Error("Encode(nil map) = nil error, want a validation error")
		}
	})

	t.Run("failing writer", func(t *testing.T) {
		if err := NewYAMLEncoder(errWriter{}).Encode(map[string]string{"A": "1"}); err == nil {
			t.Error("Encode to a failing writer = nil error, want the write error")
		}
	})

	t.Run("separator write fails on second document", func(t *testing.T) {
		enc := NewYAMLEncoder(&countDownWriter{n: 1})
		if err := enc.Encode(map[string]string{"A": "1"}); err != nil {
			t.Fatalf("Encode() #1 error = %v", err)
		}
		if err := enc.Encode(map[string]string{"B": "2"}); err == nil {
			t.Error("Encode() #2 (separator write fails) = nil, want the write error")
		}
	})
}

// TestYAMLDecoderStreamErrors pins the decoder's remaining construction and
// decode boundaries: a passed zero Config means DefaultConfig, and errors
// INSIDE later documents surface from Decode — a parse-level failure (Next
// error propagation) and a flatten collision (FlattenYAML error propagation),
// both distinct from the per-document validation error pinned by
// TestYAMLDecoderPerDocumentErrors.
func TestYAMLDecoderStreamErrors(t *testing.T) {
	t.Run("zero config means default config", func(t *testing.T) {
		dec, err := NewYAMLDecoder(strings.NewReader("a: 1\n"), Config{})
		if err != nil {
			t.Fatalf("NewYAMLDecoder(zero Config) error = %v", err)
		}
		defer func() { _ = dec.Close() }()
		if _, err := dec.Decode(); err != nil {
			t.Fatalf("Decode() through the default config error = %v", err)
		}
	})

	t.Run("duplicate key in later document surfaces the parse error", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.DuplicateKeyPolicy = DuplicateKeyError
		dec, err := NewYAMLDecoder(strings.NewReader("a: 1\n---\nb: 1\nb: 2\n"), cfg)
		if err != nil {
			t.Fatalf("NewYAMLDecoder() error = %v", err)
		}
		defer func() { _ = dec.Close() }()
		if _, err := dec.Decode(); err != nil {
			t.Fatalf("Decode() #1 error = %v", err)
		}
		if _, err := dec.Decode(); err == nil || errors.Is(err, io.EOF) {
			t.Errorf("Decode() #2 (duplicate key under Error policy) = %v, want the parse error", err)
		}
	})

	t.Run("flatten collision in later document surfaces the flatten error", func(t *testing.T) {
		dec, err := NewYAMLDecoder(strings.NewReader("a: 1\n---\nb_x: 1\nb:\n  x: 2\n"))
		if err != nil {
			t.Fatalf("NewYAMLDecoder() error = %v", err)
		}
		defer func() { _ = dec.Close() }()
		if _, err := dec.Decode(); err != nil {
			t.Fatalf("Decode() #1 error = %v", err)
		}
		if _, err := dec.Decode(); err == nil || errors.Is(err, io.EOF) {
			t.Errorf("Decode() #2 (flat-key collision) = %v, want the flatten error", err)
		}
	})
}

// TestSEC003_YAMLDecoderEncoderNilReceiver pins the nil/zero-value receiver
// contract (SEC-003): Decode/DecodeInto/Close on a nil or never-constructed
// YAMLDecoder and Encode on a nil or writer-less YAMLEncoder fail soft
// (io.EOF / error) instead of panicking, matching the package panic contract
// documented for the Loader.
func TestSEC003_YAMLDecoderEncoderNilReceiver(t *testing.T) {
	var dec *YAMLDecoder
	if _, err := dec.Decode(); !errors.Is(err, io.EOF) {
		t.Errorf("nil decoder Decode err = %v, want io.EOF", err)
	}
	var s tierBTagStruct
	if err := dec.DecodeInto(&s); !errors.Is(err, io.EOF) {
		t.Errorf("nil decoder DecodeInto err = %v, want io.EOF", err)
	}
	if err := dec.Close(); err != nil {
		t.Errorf("nil decoder Close err = %v, want nil", err)
	}

	// Zero-value decoder (not from NewYAMLDecoder): same fail-soft answers.
	var zero YAMLDecoder
	if _, err := zero.Decode(); !errors.Is(err, io.EOF) {
		t.Errorf("zero decoder Decode err = %v, want io.EOF", err)
	}
	if err := zero.Close(); err != nil {
		t.Errorf("zero decoder Close err = %v, want nil", err)
	}

	var enc *YAMLEncoder
	if err := enc.Encode(map[string]string{"A": "1"}); err == nil {
		t.Error("nil encoder Encode err = nil, want error")
	}
	var zeroEnc YAMLEncoder
	if err := zeroEnc.Encode(map[string]string{"A": "1"}); err == nil {
		t.Error("writer-less encoder Encode err = nil, want error")
	}
}

// TestStructuredFormats_EnforceForbiddenKeys verifies JSON/YAML file loads
// enforce the forbidden-keys policy the same way the .env parser does.
// Regression test: the structured parsers validated only length/pattern/value,
// so a config.json containing "PATH" or "LD_PRELOAD" bypassed the policy and
// was applied to the process environment.
func TestStructuredFormats_EnforceForbiddenKeys(t *testing.T) {
	files := map[string]string{
		"config.json": `{"PATH": "/usr/evil/bin", "LD_PRELOAD": "/tmp/evil.so", "GOOD": "1"}`,
		"config.yaml": "PATH: /usr/evil/bin\nGOOD: 1\n",
	}

	for filename, content := range files {
		t.Run(filename, func(t *testing.T) {
			fs := newTestFileSystem()
			fs.files[filename] = content

			cfg := DefaultConfig()
			cfg.Filenames = []string{filename}
			cfg.FileSystem = fs
			cfg.AutoApply = true

			_, err := New(cfg)
			if err == nil {
				t.Fatal("New() should reject a file containing forbidden keys")
			}
			if !errors.Is(err, ErrForbiddenKey) {
				t.Errorf("errors.Is(err, ErrForbiddenKey) = false, err = %v", err)
			}
			if _, ok := fs.LookupEnv("PATH"); ok {
				t.Error("PATH must not be applied to the environment")
			}
		})
	}
}
