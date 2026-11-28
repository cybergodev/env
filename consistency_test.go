package env

// Cross-layer consistency pins (CONS-001).
//
// The package documentation declares several behavioral-equivalence contracts
// that the individual layers' own tests verify only in isolation. These tests
// load ONE fixture through BOTH sides of each documented equivalence and
// require identical results, so a future change that silently diverges one
// layer fails here instead of only in a doc claim:
//
//   - package-level accessors are thin proxies of the same-named Loader
//     methods (env.go "Two Usage Modes");
//   - UnmarshalMapWithConfig parses exactly like a Loader built from the same
//     Config loading one file (UnmarshalMapWithConfig doc);
//   - YAMLDecoder.Decode and UnmarshalYAMLDocuments run the same per-document
//     pipeline (both API docs);
//   - Lookup's resolution order (exact → uppercase → dot-notation →
//     comma-index) backs every reader: GetString, GetSecure, GetSliceFrom,
//     and struct mapping (LookupInMap) alike;
//   - the typed getters share one miss/empty/invalid shape, with GetBool's
//     documented empty-value asymmetry (empty parses as false, ignoring the
//     default);
//   - GetSlice and []T struct fields agree on the quoted/unquoted element
//     grammar and diverge exactly where the docs say they do (empty elements).

import (
	"errors"
	"io"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// G1: package-level accessors == Loader methods
// ============================================================================

// sortedCopy returns a sorted copy of a key slice: Keys() order is
// unspecified (shard iteration), so order-insensitive comparison is the
// contract being pinned.
func sortedCopy(keys []string) []string {
	out := append([]string(nil), keys...)
	sort.Strings(out)
	return out
}

// TestConsistency_PackageLevelMatchesLoader runs one fixture through the
// Global Mode functions and the same-named Loader methods of the installed
// default loader and requires identical results (the documented proxy
// contract). The loader is built with New (no AutoApply), so the process
// environment is untouched.
func TestConsistency_PackageLevelMatchesLoader(t *testing.T) {
	// New with a zero Config means DefaultConfig (Filenames [".env"]): the
	// loader would then auto-load a host .env file. Build a clean loader:
	// DefaultConfig with no filenames.
	cfg := DefaultConfig()
	cfg.Filenames = nil
	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if err := setDefaultLoader(loader); err != nil {
		t.Fatalf("setDefaultLoader() error = %v", err)
	}
	defer func() { _ = ResetDefaultLoader() }()

	seed := map[string]string{
		"CONSISTENCY_HOST":     "localhost",
		"CONSISTENCY_PORT":     "8080",
		"CONSISTENCY_RATE":     "0.5",
		"CONSISTENCY_DEBUG":    "yes",
		"CONSISTENCY_TIMEOUT":  "30s",
		"CONSISTENCY_TAGLIST":  `x, " y ",z`,
		"CONSISTENCY_PASSWORD": "hunter2",
	}
	for k, v := range seed {
		if err := loader.Set(k, v); err != nil {
			t.Fatalf("Set(%q) error = %v", k, err)
		}
	}

	type pair struct {
		name string
		pkg  any
		inst any
	}
	pairs := []pair{
		{"GetString", GetString("CONSISTENCY_HOST"), loader.GetString("CONSISTENCY_HOST")},
		{"GetString default", GetString("NOPE", "d"), loader.GetString("NOPE", "d")},
		{"Lookup", func() any { v, _ := Lookup("CONSISTENCY_PORT"); return v }(),
			func() any { v, _ := loader.Lookup("CONSISTENCY_PORT"); return v }()},
		{"GetInt", GetInt("CONSISTENCY_PORT"), loader.GetInt("CONSISTENCY_PORT")},
		{"GetUint64", GetUint64("CONSISTENCY_PORT"), loader.GetUint64("CONSISTENCY_PORT")},
		{"GetFloat64", GetFloat64("CONSISTENCY_RATE"), loader.GetFloat64("CONSISTENCY_RATE")},
		{"GetBool", GetBool("CONSISTENCY_DEBUG"), loader.GetBool("CONSISTENCY_DEBUG")},
		{"GetDuration", GetDuration("CONSISTENCY_TIMEOUT"), loader.GetDuration("CONSISTENCY_TIMEOUT")},
		{"GetSlice", GetSlice[string]("CONSISTENCY_TAGLIST"), GetSliceFrom[string](loader, "CONSISTENCY_TAGLIST")},
		{"GetSlice default", GetSlice[string]("NOPE", []string{"d"}), GetSliceFrom[string](loader, "NOPE", []string{"d"})},
		// Keys() order is shard-iteration order (unspecified); the proxy
		// contract is the key SET, so compare sorted.
		{"Keys", sortedCopy(Keys()), sortedCopy(loader.Keys())},
		{"All", All(), loader.All()},
		{"Len", Len(), loader.Len()},
		{"GetSecure", func() any {
			sv := GetSecure("CONSISTENCY_PASSWORD")
			defer sv.Release()
			return sv.Reveal()
		}(), func() any {
			sv := loader.GetSecure("CONSISTENCY_PASSWORD")
			defer sv.Release()
			return sv.Reveal()
		}()},
	}
	for _, p := range pairs {
		if !reflect.DeepEqual(p.pkg, p.inst) {
			t.Errorf("%s: package-level = %v, Loader = %v (proxy contract violated)", p.name, p.pkg, p.inst)
		}
	}

	// Mutators: package-level Set/Delete must act on the same store the
	// instance methods read.
	if err := Set("CONSISTENCY_EXTRA", "v"); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if v, ok := loader.Lookup("CONSISTENCY_EXTRA"); !ok || v != "v" {
		t.Errorf("package Set not visible through the loader: %q, %v", v, ok)
	}
	if err := Delete("CONSISTENCY_EXTRA"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if _, ok := loader.Lookup("CONSISTENCY_EXTRA"); ok {
		t.Error("package Delete not visible through the loader: key still present")
	}

	// ParseInto: same struct fill through both spellings.
	var viaPkg, viaInst struct {
		Host    string        `env:"CONSISTENCY_HOST"`
		Port    int64         `env:"CONSISTENCY_PORT"`
		Debug   bool          `env:"CONSISTENCY_DEBUG"`
		Timeout time.Duration `env:"CONSISTENCY_TIMEOUT"`
	}
	if err := ParseInto(&viaPkg); err != nil {
		t.Fatalf("ParseInto() error = %v", err)
	}
	if err := loader.ParseInto(&viaInst); err != nil {
		t.Fatalf("loader.ParseInto() error = %v", err)
	}
	if !reflect.DeepEqual(viaPkg, viaInst) {
		t.Errorf("ParseInto: package-level = %+v, Loader = %+v", viaPkg, viaInst)
	}
}

// ============================================================================
// G2: UnmarshalMapWithConfig == one-file Loader load
// ============================================================================

// TestConsistency_StringParseMatchesFileLoad parses the same content through
// UnmarshalMapWithConfig and through a Loader built from the same Config
// loading it as a file (the documented identical-pipeline contract), across
// all three formats and the Prefix/expansion knobs.
func TestConsistency_StringParseMatchesFileLoad(t *testing.T) {
	contents := []struct {
		name    string
		format  FileFormat
		content string
		mutate  func(cfg Config) Config
	}{
		{"env", FormatEnv, "VAR_A=1\nVAR_B=two\n", nil},
		{"json", FormatJSON, `{"var_a":"1","var_b":"two"}`, nil},
		{"yaml", FormatYAML, "var_a: 1\nvar_b: two\n", nil},
		{"env expansion", FormatEnv, "BASE_URL=https://x\nVAR_A=${BASE_URL}/y\n", nil},
		{"env prefix", FormatEnv, "VAR_A=1\nOTHER=2\n", func(cfg Config) Config {
			cfg.Prefix = "var_" // lowercase on purpose: filtering is case-insensitive
			return cfg
		}},
		{"env duplicate-error clean doc", FormatEnv, "VAR_A=1\nVAR_B=2\n", func(cfg Config) Config {
			cfg.DuplicateKeyPolicy = DuplicateKeyError
			return cfg
		}},
		{"yaml duplicate-error clean doc", FormatYAML, "var_a: 1\nvar_b: 2\n", func(cfg Config) Config {
			cfg.DuplicateKeyPolicy = DuplicateKeyError
			return cfg
		}},
	}

	for _, tt := range contents {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Filenames = nil
			if tt.mutate != nil {
				cfg = tt.mutate(cfg)
			}

			fs := newTestFileSystem()
			filename := "consistency." + tt.format.String()
			fs.files[filename] = tt.content

			loadCfg := cfg
			loadCfg.FileSystem = fs
			loader, err := New(loadCfg)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			defer func() { _ = loader.Close() }()
			if err := loader.LoadFiles(filename); err != nil {
				t.Fatalf("LoadFiles() error = %v", err)
			}

			parsed, err := UnmarshalMapWithConfig(cfg, tt.content, tt.format)
			if err != nil {
				t.Fatalf("UnmarshalMapWithConfig() error = %v", err)
			}

			loaded := loader.All()
			if !reflect.DeepEqual(loaded, parsed) {
				t.Errorf("file load = %v, string parse = %v (pipeline parity violated)", loaded, parsed)
			}
		})
	}
}

// ============================================================================
// G3: typed getter value-state semantics
// ============================================================================

// TestConsistency_TypedGetterValueSemantics pins the shared miss/empty/
// invalid/valid shape of the six typed getters — including GetBool's
// documented asymmetry (an existing-but-empty value parses as false and
// ignores the default, unlike the numeric getters whose empty value fails
// parsing and falls back).
func TestConsistency_TypedGetterValueSemantics(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Filenames = nil
	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = loader.Close() }()

	mustSet := func(key, value string) {
		t.Helper()
		if err := loader.Set(key, value); err != nil {
			t.Fatalf("Set(%q, %q) error = %v", key, value, err)
		}
	}
	mustSet("C_EMPTY", "")
	mustSet("C_BAD", "abc")
	mustSet("C_NUM", "8080")

	const dflt = "_DEFAULT_"
	cases := []struct {
		name string
		get  func(*Loader) any
		want any
	}{
		// GetString: only a MISSING key consults the default; every present
		// value — empty or invalid-looking — IS the string value.
		{"GetString missing", func(l *Loader) any { return l.GetString("C_MISSING", dflt) }, dflt},
		{"GetString empty is the value", func(l *Loader) any { return l.GetString("C_EMPTY", dflt) }, ""},
		{"GetString invalid is the value", func(l *Loader) any { return l.GetString("C_BAD", dflt) }, "abc"},
		// Numeric getters: empty and invalid both fail parsing → default.
		{"GetInt missing", func(l *Loader) any { return l.GetInt("C_MISSING", -7) }, int64(-7)},
		{"GetInt empty falls back", func(l *Loader) any { return l.GetInt("C_EMPTY", -7) }, int64(-7)},
		{"GetInt invalid falls back", func(l *Loader) any { return l.GetInt("C_BAD", -7) }, int64(-7)},
		{"GetInt valid", func(l *Loader) any { return l.GetInt("C_NUM") }, int64(8080)},
		{"GetUint64 empty falls back", func(l *Loader) any { return l.GetUint64("C_EMPTY", 9) }, uint64(9)},
		{"GetFloat64 empty falls back", func(l *Loader) any { return l.GetFloat64("C_EMPTY", 2.5) }, float64(2.5)},
		{"GetDuration empty falls back", func(l *Loader) any { return l.GetDuration("C_EMPTY", 7*time.Second) }, 7 * time.Second},
		{"GetDuration bare number falls back", func(l *Loader) any { return l.GetDuration("C_NUM", 7*time.Second) }, 7 * time.Second}, // no unit → parse failure
		// GetBool: the documented asymmetry — an EMPTY value parses as false
		// (an empty string is a valid explicit value), the default is ignored.
		{"GetBool empty ignores default", func(l *Loader) any { return l.GetBool("C_EMPTY", true) }, false},
		{"GetBool invalid falls back", func(l *Loader) any { return l.GetBool("C_BAD", true) }, true},
		{"GetBool missing with default", func(l *Loader) any { return l.GetBool("C_MISSING", true) }, true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.get(loader); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("%s = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

// ============================================================================
// G4: YAMLDecoder == UnmarshalYAMLDocuments
// ============================================================================

// TestConsistency_YAMLDecoderMatchesUnmarshalYAMLDocuments decodes one
// multi-document stream through the streaming and one-shot APIs and requires
// identical document slices — bare, and under a Prefix config.
func TestConsistency_YAMLDecoderMatchesUnmarshalYAMLDocuments(t *testing.T) {
	stream := "a: 1\n---\nb: 2\n---\n---\nc: 3\n" // includes one empty document

	t.Run("default config", func(t *testing.T) {
		oneShot, err := UnmarshalYAMLDocuments(stream)
		if err != nil {
			t.Fatalf("UnmarshalYAMLDocuments() error = %v", err)
		}
		dec, err := NewYAMLDecoder(strings.NewReader(stream))
		if err != nil {
			t.Fatalf("NewYAMLDecoder() error = %v", err)
		}
		defer func() { _ = dec.Close() }()

		var streamed []map[string]string
		for {
			doc, err := dec.Decode()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Decode() error = %v", err)
			}
			streamed = append(streamed, doc)
		}
		if !reflect.DeepEqual(oneShot, streamed) {
			t.Errorf("one-shot = %v, streamed = %v (decoder parity violated)", oneShot, streamed)
		}
	})

	t.Run("prefix filter", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Prefix = "b"

		oneShot, err := UnmarshalYAMLDocumentsWithConfig(cfg, stream)
		if err != nil {
			t.Fatalf("UnmarshalYAMLDocumentsWithConfig() error = %v", err)
		}
		dec, err := NewYAMLDecoder(strings.NewReader(stream), cfg)
		if err != nil {
			t.Fatalf("NewYAMLDecoder() error = %v", err)
		}
		defer func() { _ = dec.Close() }()

		var streamed []map[string]string
		for {
			doc, err := dec.Decode()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Decode() error = %v", err)
			}
			streamed = append(streamed, doc)
		}
		if !reflect.DeepEqual(oneShot, streamed) {
			t.Errorf("one-shot = %v, streamed = %v (prefix parity violated)", oneShot, streamed)
		}
	})

	t.Run("DecodeInto matches UnmarshalInto", func(t *testing.T) {
		type target struct {
			B int64 `env:"B"`
		}
		var viaDecoder target
		dec, err := NewYAMLDecoder(strings.NewReader(stream))
		if err != nil {
			t.Fatalf("NewYAMLDecoder() error = %v", err)
		}
		defer func() { _ = dec.Close() }()
		if _, err := dec.Decode(); err != nil { // skip the first document
			t.Fatalf("Decode() error = %v", err)
		}
		if err := dec.DecodeInto(&viaDecoder); err != nil {
			t.Fatalf("DecodeInto() error = %v", err)
		}

		docs, err := UnmarshalYAMLDocuments(stream)
		if err != nil {
			t.Fatalf("UnmarshalYAMLDocuments() error = %v", err)
		}
		var viaUnmarshal target
		if err := UnmarshalInto(docs[1], &viaUnmarshal); err != nil {
			t.Fatalf("UnmarshalInto() error = %v", err)
		}
		if !reflect.DeepEqual(viaDecoder, viaUnmarshal) {
			t.Errorf("DecodeInto = %+v, UnmarshalInto = %+v", viaDecoder, viaUnmarshal)
		}
	})
}

// ============================================================================
// G5: key resolution parity across every reader
// ============================================================================

// TestConsistency_KeyResolutionAcrossReaders stores mixed-case, dotted, and
// comma-list keys once and requires Lookup, GetString, GetSecure,
// GetSliceFrom, the comma-index fallback, and struct mapping to resolve them
// identically (the shared exact → uppercase → dot-notation order).
func TestConsistency_KeyResolutionAcrossReaders(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Filenames = nil
	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = loader.Close() }()

	// Stored spellings mirror real loads: structured formats flatten to
	// UPPERCASE keys (buildFlatKey); a literal dotted key keeps its dots.
	// The readers must then resolve ANY query spelling via the documented
	// exact -> uppercase -> dot-notation order.
	for k, v := range map[string]string{
		"APP_HOST":   "h",     // canonical uppercase form
		"app.db.url": "dsn",   // literal dotted key (YAML-style store entry)
		"LIST":       "x,y,z", // comma list for the indexed fallback
	} {
		if err := loader.Set(k, v); err != nil {
			t.Fatalf("Set(%q, %q) error = %v", k, v, err)
		}
	}

	if v, ok := loader.Lookup("app_host"); !ok || v != "h" {
		t.Errorf("Lookup lowercase = %q, %v, want h, true", v, ok)
	}
	if v, ok := loader.Lookup("APP_HOST"); !ok || v != "h" {
		t.Errorf("Lookup uppercase = %q, %v, want h, true", v, ok)
	}
	if v := loader.GetString("App_Host", "d"); v != "h" {
		t.Errorf("GetString mixed case = %q, want %q", v, "h")
	}
	if sv := loader.GetSecure("app_host"); sv == nil || sv.Reveal() != "h" {
		t.Errorf("GetSecure lowercase resolved %v, want the mixed-case entry", sv)
	} else {
		sv.Release()
	}
	// The slice reader shares the candidate order: it resolves the scalar
	// under APP_HOST through the same candidates Lookup uses...
	if got := GetSliceFrom[string](loader, "app_host"); !reflect.DeepEqual(got, []string{"h"}) {
		t.Errorf("GetSliceFrom scalar resolution = %v, want [h]", got)
	}
	// ...and its comma-separated fallback engages on the same terms.
	if got := GetSliceFrom[string](loader, "LIST"); !reflect.DeepEqual(got, []string{"x", "y", "z"}) {
		t.Errorf("GetSliceFrom comma fallback = %v, want [x y z]", got)
	}
	if v, ok := loader.Lookup("list.0"); !ok || v != "x" {
		t.Errorf("Lookup comma-index fallback = %q, %v, want x, true", v, ok)
	}
	if v, ok := loader.Lookup("app.db.url"); !ok || v != "dsn" {
		t.Errorf("Lookup literal dotted key = %q, %v, want dsn, true", v, ok)
	}

	// Struct mapping shares the resolution: the env tag resolves the
	// mixed-case stored key case-insensitively.
	var fromLoader struct {
		Host string `env:"app_host"`
		URL  string `env:"app.db.url"`
	}
	if err := loader.ParseInto(&fromLoader); err != nil {
		t.Fatalf("ParseInto() error = %v", err)
	}
	if fromLoader.Host != "h" || fromLoader.URL != "dsn" {
		t.Errorf("ParseInto = %+v, want host=h url=dsn (struct mapping must share Lookup's resolution)", fromLoader)
	}

	// ...and the standalone map path (UnmarshalInto → LookupInMap) agrees.
	var fromMap struct {
		Host string `env:"app_host"`
	}
	if err := UnmarshalInto(loader.All(), &fromMap); err != nil {
		t.Fatalf("UnmarshalInto() error = %v", err)
	}
	if fromMap.Host != "h" {
		t.Errorf("UnmarshalInto host = %q, want %q", fromMap.Host, "h")
	}
}

// ============================================================================
// G6: GetSlice == []T struct field (and the documented divergences)
// ============================================================================

// TestConsistency_GetSliceMatchesStructSliceField requires the two comma-list
// readers to agree on the quoted/unquoted element grammar, and pins the two
// divergences the UnmarshalInto doc states: struct string fields PRESERVE
// empty elements while GetSlice skips them, and an empty element is a
// conversion error for struct numeric fields while GetSlice skips it.
func TestConsistency_GetSliceMatchesStructSliceField(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Filenames = nil
	loader, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() { _ = loader.Close() }()

	mustSet := func(key, value string) {
		t.Helper()
		if err := loader.Set(key, value); err != nil {
			t.Fatalf("Set(%q, %q) error = %v", key, value, err)
		}
	}

	// Agreement: quoted elements preserve whitespace for BOTH readers.
	mustSet("C_TAGS", `x, " y ",z`)
	got := GetSliceFrom[string](loader, "C_TAGS")
	if !reflect.DeepEqual(got, []string{"x", " y ", "z"}) {
		t.Fatalf("GetSliceFrom = %q, want [x ' y ' z]", got)
	}
	var tags struct {
		Tags []string `env:"C_TAGS"`
	}
	if err := UnmarshalInto(loader.All(), &tags); err != nil {
		t.Fatalf("UnmarshalInto() error = %v", err)
	}
	if !reflect.DeepEqual(tags.Tags, got) {
		t.Errorf("struct field = %q, GetSliceFrom = %q (element grammar parity violated)", tags.Tags, got)
	}

	// Divergence 1 (documented): empty string elements.
	mustSet("C_GAPS", "a,,b")
	if got := GetSliceFrom[string](loader, "C_GAPS"); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("GetSliceFrom empty-skip = %q, want [a b]", got)
	}
	var gaps struct {
		Tags []string `env:"C_GAPS"`
	}
	if err := UnmarshalInto(loader.All(), &gaps); err != nil {
		t.Fatalf("UnmarshalInto() error = %v", err)
	}
	if !reflect.DeepEqual(gaps.Tags, []string{"a", "", "b"}) {
		t.Errorf("struct empty-preserve = %q, want [a '' b]", gaps.Tags)
	}

	// Divergence 2 (documented): an empty element is a conversion error for
	// struct numeric slices, while GetSlice[int] skips it.
	mustSet("C_NUMS", "1,,2")
	if got := GetSliceFrom[int64](loader, "C_NUMS"); !reflect.DeepEqual(got, []int64{1, 2}) {
		t.Errorf("GetSliceFrom[int64] = %v, want [1 2]", got)
	}
	var nums struct {
		Nums []int64 `env:"C_NUMS"`
	}
	if err := UnmarshalInto(loader.All(), &nums); err == nil {
		t.Error("UnmarshalInto empty numeric element = nil error, want conversion error")
	}
}
