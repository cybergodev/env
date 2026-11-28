package env_test

// Public-YAML-surface regression pins (merged from the former
// yaml_multidoc_test.go, yaml_cookie_review_test.go and yaml_tierb_test.go):
//
//   - Tier A subset hardening: multi-document parsing, the loud rejections of
//     unsupported YAML features (anchors/aliases/tags, invalid nesting), the
//     supported document-end marker and zero-indent sequences, and Unicode
//     escapes with their verbatim fallback;
//   - cookie-style values under dotted keys (values containing '=', ';',
//     spaces, '+', '/', embedded double quotes and inline JSON regions must
//     round-trip whole, and Marshal must re-quote them so a reload is
//     lossless — the simplified shape is pinned by
//     TestSEC06_MarshalOutputIsLoadable);
//   - Tier B: the env → yaml → json struct-tag chain (incl. ,inline and
//     ,omitempty), TypeError aggregation, nested YAML marshal output with
//     literal-block scalars, and the streaming YAMLDecoder/YAMLEncoder pair,
//     including its construction-time error branches.

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cybergodev/env"
)

// ============================================================================
// Multi-document API and subset hardening
// ============================================================================

func TestUnmarshalYAMLDocuments_Basic(t *testing.T) {
	docs, err := env.UnmarshalYAMLDocuments("a: 1\n---\nb:\n  c: 2\n")
	if err != nil {
		t.Fatalf("UnmarshalYAMLDocuments() error = %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("document count = %d, want 2", len(docs))
	}
	if docs[0]["A"] != "1" {
		t.Errorf("docs[0] = %v, want A=1", docs[0])
	}
	if docs[1]["B_C"] != "2" {
		t.Errorf("docs[1] = %v, want B_C=2", docs[1])
	}
}

func TestUnmarshalYAMLDocuments_SeparatorShapes(t *testing.T) {
	// Leading separator, '...' terminators, and adjacent separators (empty
	// documents are skipped, so the trailing '---' adds nothing).
	docs, err := env.UnmarshalYAMLDocuments("---\na: 1\n...\n---\nb: 2\n...\n---\n---\nc: 3\n")
	if err != nil {
		t.Fatalf("UnmarshalYAMLDocuments() error = %v", err)
	}
	if len(docs) != 3 {
		t.Fatalf("document count = %d, want 3 (empty documents skipped)", len(docs))
	}
	for i, want := range []string{"A", "B", "C"} {
		if _, ok := docs[i][want]; !ok {
			t.Errorf("docs[%d] = %v, want key %q", i, docs[i], want)
		}
	}
}

func TestUnmarshalYAMLDocuments_EmptyStream(t *testing.T) {
	docs, err := env.UnmarshalYAMLDocuments("")
	if err != nil {
		t.Fatalf("UnmarshalYAMLDocuments(empty) error = %v", err)
	}
	if len(docs) != 0 {
		t.Errorf("UnmarshalYAMLDocuments(empty) = %d documents, want 0", len(docs))
	}
}

func TestUnmarshalYAMLDocuments_PerDocumentValidation(t *testing.T) {
	// A key the loader's key pattern rejects fails the whole call, even in a
	// later document.
	if _, err := env.UnmarshalYAMLDocuments("a: 1\n---\n1: bad\n"); err == nil {
		t.Error("invalid key in document 2: UnmarshalYAMLDocuments() = nil error, want error")
	}

	// RequiredKeys are enforced per document.
	cfg := env.DefaultConfig()
	cfg.RequiredKeys = []string{"A"}
	if _, err := env.UnmarshalYAMLDocumentsWithConfig(cfg, "A: 1\n---\nB: 2\n"); err == nil {
		t.Error("document 2 missing required key A: want error")
	}
	if _, err := env.UnmarshalYAMLDocumentsWithConfig(cfg, "A: 1\n---\nA: 2\n"); err != nil {
		t.Errorf("both documents satisfy RequiredKeys: error = %v", err)
	}
}

// TestUnmarshalYAMLDocuments_ConfigValidation pins the with-config entry's
// rejected configuration shapes: a partially-set Config (ErrInvalidConfig)
// and a policy-violating DuplicateKeyPolicy are loud, never defaulted
// silently.
func TestUnmarshalYAMLDocuments_ConfigValidation(t *testing.T) {
	invalid := env.DefaultConfig()
	invalid.JSONMaxDepth = 101 // out of the documented 1..100 range
	if _, err := env.UnmarshalYAMLDocumentsWithConfig(invalid, "a: 1\n"); !errors.Is(err, env.ErrInvalidConfig) {
		t.Errorf("invalid config: error = %v, want ErrInvalidConfig", err)
	}
}

func TestUnmarshalYAMLDocuments_DuplicateKeyPolicy(t *testing.T) {
	cfg := env.DefaultConfig()
	cfg.DuplicateKeyPolicy = env.DuplicateKeyError
	_, err := env.UnmarshalYAMLDocumentsWithConfig(cfg, "a: 1\na: 2\n")
	if !errors.Is(err, env.ErrDuplicateKey) {
		t.Errorf("error = %v, want ErrDuplicateKey via errors.Is", err)
	}
}

func TestUnmarshalYAMLDocuments_PrefixFilter(t *testing.T) {
	cfg := env.DefaultConfig()
	cfg.Prefix = "APP"
	docs, err := env.UnmarshalYAMLDocumentsWithConfig(cfg, "app_x: 1\nother: 2\n---\napp_y: 3\n")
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
		m, err := env.UnmarshalMap(input, env.FormatYAML)
		if err == nil {
			t.Errorf("UnmarshalMap(%q) = %v, nil error; want rejection", input, m)
		}
	}
}

func TestUnmarshalMap_YAMLDocEndAccepted(t *testing.T) {
	m, err := env.UnmarshalMap("a: 1\n...\n", env.FormatYAML)
	if err != nil {
		t.Fatalf("UnmarshalMap() error = %v", err)
	}
	if m["A"] != "1" {
		t.Errorf("m = %v, want A=1", m)
	}
}

func TestUnmarshalMap_YAMLZeroIndentSequence(t *testing.T) {
	m, err := env.UnmarshalMap("list:\n- a\n- b\n", env.FormatYAML)
	if err != nil {
		t.Fatalf("zero-indent sequence: UnmarshalMap() error = %v", err)
	}
	if m["LIST_0"] != "a" || m["LIST_1"] != "b" {
		t.Errorf("m = %v, want LIST_0=a LIST_1=b", m)
	}

	m, err = env.UnmarshalMap("outer:\n  m:\n  - a\n  - b\n", env.FormatYAML)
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
		m, err := env.UnmarshalMap(tt.input, env.FormatYAML)
		if err != nil {
			t.Errorf("%s: UnmarshalMap() error = %v", tt.name, err)
			continue
		}
		if got := m["S"]; got != tt.want {
			t.Errorf("%s: S = %q, want %q", tt.name, got, tt.want)
		}
	}

	if _, err := env.UnmarshalMap("s: \"\\u0000\"\n", env.FormatYAML); err == nil {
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
	err := env.RegisterParser(env.FileFormat(99), func(_ env.Config, _ *env.ComponentFactory) (env.EnvParser, error) {
		return nopParser{}, nil
	})
	if err != nil {
		t.Fatalf("RegisterParser() error = %v", err)
	}

	docs, err := env.UnmarshalYAMLDocuments("a: 1\n---\nb: 2\n")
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

func TestYAML_CookieValueUnderDottedKey(t *testing.T) {
	m, err := env.UnmarshalMap(reviewCookieYAML, env.FormatYAML)
	if err != nil {
		t.Fatalf("UnmarshalMap error: %v", err)
	}
	if len(m) != 1 {
		t.Errorf("want exactly 1 entry, got %d: %v", len(m), m)
	}
	if got := m["APNEWS.COM"]; got != reviewCookieValue {
		t.Errorf("value round-trip mismatch:\n got: %.60q...\nwant: %.60q...", got, reviewCookieValue)
	}
}

func TestYAML_CookieValueLoaderLookup(t *testing.T) {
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

	cfg := env.DefaultConfig()
	cfg.Filenames = []string{"config.yaml"}
	loader, err := env.New(cfg)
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
}

func TestYAML_CookieValueMarshalRoundTrip(t *testing.T) {
	out, err := env.Marshal(map[string]string{"apnews.com": reviewCookieValue}, env.FormatYAML)
	if err != nil {
		t.Fatalf("Marshal error: %v", err)
	}
	back, err := env.UnmarshalMap(out, env.FormatYAML)
	if err != nil {
		t.Fatalf("re-parse of Marshal output failed: %v\noutput:\n%s", err, out)
	}
	if got := back["APNEWS.COM"]; got != reviewCookieValue {
		t.Errorf("Marshal round-trip mismatch:\n got: %.60q...\nwant: %.60q...\nmarshaled:\n%s", got, reviewCookieValue, out)
	}
}

// ============================================================================
// Tag chain (env → yaml → json → field name)
// ============================================================================

type tierBTagStruct struct {
	Host string `yaml:"host_name"`
	Port int    `json:"port_number"`
	Name string `env:"REAL_NAME" yaml:"ignored_name"`
}

func TestUnmarshalStructTagChain(t *testing.T) {
	var s tierBTagStruct
	err := env.UnmarshalStruct("host_name: from-yaml\nport_number: 8080\nREAL_NAME: env-wins\nignored_name: nope\n", &s, env.FormatYAML)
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
}

func TestMarshalStructTagChain(t *testing.T) {
	m, err := env.MarshalStruct(tierBTagStruct{Host: "h", Port: 1, Name: "n"})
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
}

func TestTagChainSkipMarker(t *testing.T) {
	type s struct {
		Hidden  string `yaml:"-"`
		Kept    string `env:"KEPT"`
		Hidden2 string `env:"-" yaml:"not_used"`
	}
	m, err := env.MarshalStruct(s{Hidden: "h", Kept: "k", Hidden2: "x"})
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
}

type tierBInner struct {
	Host string `yaml:"host"`
}

type tierBInline struct {
	Inner tierBInner `yaml:",inline"`
	Outer string     `env:"OUTER"`
}

func TestTagChainInline(t *testing.T) {
	m, err := env.MarshalStruct(tierBInline{Inner: tierBInner{Host: "h"}, Outer: "o"})
	if err != nil {
		t.Fatalf("MarshalStruct() error = %v", err)
	}
	if m["host"] != "h" {
		t.Errorf("inline must merge into the parent key space: got %v", m)
	}
	if m["OUTER"] != "o" {
		t.Errorf("OUTER = %q, want o", m["OUTER"])
	}

	var back tierBInline
	if err := env.UnmarshalInto(map[string]string{"HOST": "h", "OUTER": "o"}, &back); err != nil {
		t.Fatalf("UnmarshalInto() error = %v", err)
	}
	if back.Inner.Host != "h" {
		t.Errorf("inline unmarshal: Inner.Host = %q, want h", back.Inner.Host)
	}
}

type tierBOmit struct {
	Name string `yaml:"name"`
	Zero int    `yaml:"count,omitempty"`
	One  int    `yaml:"count2,omitempty"`
}

func TestTagChainOmitEmptyMarshal(t *testing.T) {
	m, err := env.MarshalStruct(tierBOmit{Name: "n"})
	if err != nil {
		t.Fatalf("MarshalStruct() error = %v", err)
	}
	if _, ok := m["count"]; ok {
		t.Errorf(",omitempty must drop zero values: got %v", m)
	}
	if m["name"] != "n" {
		t.Errorf("name = %q, want n", m["name"])
	}

	m, err = env.MarshalStruct(tierBOmit{Name: "n", One: 1})
	if err != nil {
		t.Fatalf("MarshalStruct() error = %v", err)
	}
	if m["count2"] != "1" {
		t.Errorf("count2 = %q, want 1 (non-zero kept)", m["count2"])
	}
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
	err := env.UnmarshalInto(map[string]string{
		"AGE":   "not-a-number",
		"RATIO": "also-bad",
		"WAIT":  "not-a-duration",
		"OK":    "fine",
	}, &out)

	if !env.IsTypeError(err) {
		t.Fatalf("error = %v, want a *TypeError", err)
	}
	var te *env.TypeError
	_ = errors.As(err, &te)
	if len(te.Errors) != 3 {
		t.Fatalf("aggregated %d errors, want 3 (got: %v)", len(te.Errors), err)
	}
	// Every individual field error stays reachable via errors.As.
	var me *env.MarshalError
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
	err = env.UnmarshalInto(map[string]string{"AGE": "bad"}, &one)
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
	out, err := env.Marshal(map[string]string{
		"APP_NAME": "myapp",
		"DEBUG":    "true",
	}, env.FormatYAML)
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
	out, err := env.Marshal(map[string]string{"A": "x", "A_B": "y"}, env.FormatYAML)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if out != "A: x\nA_B: y\n" {
		t.Errorf("conflict fallback: got\n%q", out)
	}

	// Empty underscore segments would nest under an empty mapping key, which
	// the reader rejects — such keys stay flat.
	for _, key := range []string{"A__B", "A_", "_A"} {
		out, err := env.Marshal(map[string]string{key: "v"}, env.FormatYAML)
		if err != nil {
			t.Fatalf("Marshal(%q) error = %v", key, err)
		}
		if out != key+": v\n" {
			t.Errorf("empty-segment key %q: got\n%q, want flat output", key, out)
		}
	}
}

func TestMarshalYAMLLiteralBlocks(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"clip", "line1\nline2\n"},
		{"strip", "line1\nline2"},
		{"keep", "line1\n\n\n"},
		{"interior blank", "a\n\nb\n"},
		{"leading indent preserved", "  indented\nplain\n"},
		{"hash line stays data", "# not a comment\nvalue\n"},
	}
	for _, tt := range cases {
		out, err := env.Marshal(map[string]string{"KEY": tt.value}, env.FormatYAML)
		if err != nil {
			t.Fatalf("%s: Marshal() error = %v", tt.name, err)
		}
		if !strings.Contains(out, "KEY: |") {
			t.Errorf("%s: expected a literal block, got\n%q", tt.name, out)
		}
		back, err := env.UnmarshalMap(out, env.FormatYAML)
		if err != nil {
			t.Fatalf("%s: re-parse error = %v (output:\n%s)", tt.name, err, out)
		}
		if got := back["KEY"]; got != tt.value {
			t.Errorf("%s: round trip changed the value:\ngot  %q\nwant %q\noutput:\n%s", tt.name, got, tt.value, out)
		}
	}
}

func TestMarshalYAMLBlockFallbacks(t *testing.T) {
	// Values that cannot round-trip as literal blocks keep the quoted form,
	// which round-trips unconditionally.
	cases := map[string]string{
		"carriage return": "a\r\nb",
		"whitespace line": "a\n \nb",
		"pure newlines":   "\n\n",
		"single line":     "plain",
	}
	for name, value := range cases {
		out, err := env.Marshal(map[string]string{"KEY": value}, env.FormatYAML)
		if err != nil {
			t.Fatalf("%s: Marshal() error = %v", name, err)
		}
		if strings.Contains(out, "KEY: |") {
			t.Errorf("%s: value must not use a literal block, got\n%q", name, out)
		}
		back, err := env.UnmarshalMap(out, env.FormatYAML)
		if err != nil {
			t.Fatalf("%s: re-parse error = %v (output:\n%s)", name, err, out)
		}
		if got := back["KEY"]; got != value {
			t.Errorf("%s: round trip changed the value:\ngot  %q\nwant %q\noutput:\n%s", name, got, value, out)
		}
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
	data, err := env.Marshal(original, env.FormatYAML)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	back, err := env.UnmarshalMap(data, env.FormatYAML)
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
	data, err = env.Marshal(lower, env.FormatYAML)
	if err != nil {
		t.Fatalf("Marshal(lowercase) error = %v", err)
	}
	back, err = env.UnmarshalMap(data, env.FormatYAML)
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
	dec, err := env.NewYAMLDecoder(strings.NewReader("a: 1\n---\nb:\n  c: 2\n...\n---\nd: 4\n"))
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
	dec, err := env.NewYAMLDecoder(strings.NewReader("host_name: first\nport: 1\n---\nhost_name: second\nport: 2\n"))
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
	cfg := env.DefaultConfig()
	cfg.Prefix = "APP"
	dec, err := env.NewYAMLDecoder(strings.NewReader("app_x: 1\nother: 2\n"), cfg)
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
	if _, err := env.NewYAMLDecoder(strings.NewReader("a: 1\n"), env.DefaultConfig(), env.DefaultConfig()); !errors.Is(err, env.ErrInvalidConfig) {
		t.Errorf("two Configs: error = %v, want ErrInvalidConfig", err)
	}
}

// TestYAMLDecoderConstructionErrors drives NewYAMLDecoder's error branches:
// a failing reader (generic read failure), a size-limit violation
// (FileError size_check), a partially-set config (ErrInvalidConfig), and a
// document the lexer rejects during the eager tokenization.
func TestYAMLDecoderConstructionErrors(t *testing.T) {
	readErr := errors.New("reader boom")
	if _, err := env.NewYAMLDecoder(errReader{readErr}); err == nil || !errors.Is(err, readErr) {
		t.Errorf("failing reader: error = %v, want the reader's error", err)
	}

	cfg := env.DefaultConfig()
	cfg.MaxFileSize = 8
	if _, err := env.NewYAMLDecoder(strings.NewReader("key: value-way-longer-than-8\n"), cfg); err == nil {
		t.Error("size-limit violation: error = nil, want FileError size_check")
	}

	invalid := env.DefaultConfig()
	invalid.JSONMaxDepth = 101 // out of the documented 1..100 range
	if _, err := env.NewYAMLDecoder(strings.NewReader("a: 1\n"), invalid); !errors.Is(err, env.ErrInvalidConfig) {
		t.Errorf("invalid config: error = %v, want ErrInvalidConfig", err)
	}

	if _, err := env.NewYAMLDecoder(strings.NewReader("a: 'unterminated\n")); err == nil {
		t.Error("lexer error at stream construction: error = nil, want error")
	}
}

// TestYAMLDecoderPerDocumentErrors drives the decode-time error branches:
// per-document key validation failure and an invalid stream handed to
// DecodeInto (io.EOF surfaces there the same as in Decode).
func TestYAMLDecoderPerDocumentErrors(t *testing.T) {
	dec, err := env.NewYAMLDecoder(strings.NewReader("a: 1\n---\n1: bad\n"))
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

// errReader fails every Read with err.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestYAMLEncoderRoundTrip(t *testing.T) {
	var b strings.Builder
	enc := env.NewYAMLEncoder(&b)
	if err := enc.Encode(map[string]string{"A": "1", "MULTI": "one\ntwo\n"}); err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	if err := enc.Encode(map[string]string{"B": "2"}); err != nil {
		t.Fatalf("Encode() #2 error = %v", err)
	}

	docs, err := env.UnmarshalYAMLDocuments(b.String())
	if err != nil {
		t.Fatalf("UnmarshalYAMLDocuments() error = %v (stream:\n%s)", err, b.String())
	}
	if len(docs) != 2 || docs[0]["A"] != "1" || docs[0]["MULTI"] != "one\ntwo\n" || docs[1]["B"] != "2" {
		t.Fatalf("round trip: docs = %v (stream:\n%s)", docs, b.String())
	}
}

func TestYAMLEncoderRejectsBadKeys(t *testing.T) {
	var b strings.Builder
	enc := env.NewYAMLEncoder(&b)
	if err := enc.Encode(map[string]string{"bad key!": "v"}); err == nil {
		t.Error("Encode() with an unloadable key = nil error, want *MarshalError")
	}
	if b.Len() != 0 {
		t.Errorf("failed Encode must not write partial output, got %q", b.String())
	}
}

// TestYAMLEncoderInputErrors drives Encode's remaining input branches: an
// unsupported input type (toMap → MarshalStruct error), a nil map (the
// documented "data cannot be nil" validation), and a failing writer.
func TestYAMLEncoderInputErrors(t *testing.T) {
	enc := env.NewYAMLEncoder(&strings.Builder{})
	if err := enc.Encode(123); err == nil {
		t.Error("Encode(123) = nil error, want a toMap conversion error")
	}
	if err := enc.Encode(map[string]string(nil)); err == nil {
		t.Error("Encode(nil map) = nil error, want a validation error")
	}
	if err := env.NewYAMLEncoder(errWriter{}).Encode(map[string]string{"A": "1"}); err == nil {
		t.Error("Encode to a failing writer = nil error, want the write error")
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

// TestYAMLEncoderSecondDocumentWriteError pins writeDocument's separator
// branch: the "---\n" emitted before every document after the first is a
// distinct Write whose failure must surface from Encode (the round-trip and
// input-error tests only ever fail the FIRST write).
func TestYAMLEncoderSecondDocumentWriteError(t *testing.T) {
	enc := env.NewYAMLEncoder(&countDownWriter{n: 1})
	if err := enc.Encode(map[string]string{"A": "1"}); err != nil {
		t.Fatalf("Encode() #1 error = %v", err)
	}
	if err := enc.Encode(map[string]string{"B": "2"}); err == nil {
		t.Error("Encode() #2 (separator write fails) = nil, want the write error")
	}
}

// TestYAMLDecoderZeroConfigAndStreamErrors pins the decoder's remaining
// construction and decode boundaries: a passed zero Config means
// DefaultConfig, a PARSE failure inside a later document surfaces from
// Decode (stream.Next error propagation — distinct from the per-document
// validation error), and a flatten collision inside a later document
// surfaces from Decode (FlattenYAML error propagation).
func TestYAMLDecoderZeroConfigAndStreamErrors(t *testing.T) {
	dec, err := env.NewYAMLDecoder(strings.NewReader("a: 1\n"), env.Config{})
	if err != nil {
		t.Fatalf("NewYAMLDecoder(zero Config) error = %v", err)
	}
	defer func() { _ = dec.Close() }()
	if _, err := dec.Decode(); err != nil {
		t.Fatalf("Decode() through the default config error = %v", err)
	}
	if _, err := dec.Decode(); !errors.Is(err, io.EOF) {
		t.Errorf("Decode() at stream end = %v, want io.EOF", err)
	}

	cfg := env.DefaultConfig()
	cfg.DuplicateKeyPolicy = env.DuplicateKeyError
	dec, err = env.NewYAMLDecoder(strings.NewReader("a: 1\n---\nb: 1\nb: 2\n"), cfg)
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

	dec, err = env.NewYAMLDecoder(strings.NewReader("a: 1\n---\nb_x: 1\nb:\n  x: 2\n"))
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
}

// TestSEC003_YAMLDecoderEncoderNilReceiver pins the nil/zero-value receiver
// contract (SEC-003): Decode/DecodeInto/Close on a nil or never-constructed
// YAMLDecoder and Encode on a nil or writer-less YAMLEncoder fail soft
// (io.EOF / error) instead of panicking, matching the package panic contract
// documented for the Loader.
func TestSEC003_YAMLDecoderEncoderNilReceiver(t *testing.T) {
	var dec *env.YAMLDecoder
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
	var zero env.YAMLDecoder
	if _, err := zero.Decode(); !errors.Is(err, io.EOF) {
		t.Errorf("zero decoder Decode err = %v, want io.EOF", err)
	}
	if err := zero.Close(); err != nil {
		t.Errorf("zero decoder Close err = %v, want nil", err)
	}

	var enc *env.YAMLEncoder
	if err := enc.Encode(map[string]string{"A": "1"}); err == nil {
		t.Error("nil encoder Encode err = nil, want error")
	}
	var zeroEnc env.YAMLEncoder
	if err := zeroEnc.Encode(map[string]string{"A": "1"}); err == nil {
		t.Error("writer-less encoder Encode err = nil, want error")
	}
}
