package internal

import (
	"errors"
	"sort"
	"strings"
	"testing"
	"time"
)

// ============================================================================
// YAML Parser Tests
// ============================================================================
//
// Coverage map for this file:
//   - TestYAMLParser_Structure: every parse-pipeline shape (table-driven,
//     through the public ParseYAML API).
//   - TestYAMLParser_TokenLevelBranches and the direct-construction tests
//     below: defensive branches the lexer never emits.
//
// Lexer-level behavior (quoting, escapes, colons-in-values, comment
// stripping, line endings, token counts) is pinned authoritatively in
// yaml_lexer_test.go and is deliberately not retested here.

// iyValueKeys returns the sorted keys of a parsed Value map for failure
// messages. (keysOf in yaml_flatten_test.go serves the same purpose for
// map[string]string and is shared with json_flatten_test.go.)
func iyValueKeys(m map[string]*Value) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestYAMLParser_Structure exercises the structural branches of parseMap,
// parseArray, and parseNestedValue through the full ParseYAML pipeline:
// basic nesting, arrays, comments before nested content, blank lines,
// dedents, array items at EOF, nested array/map combinations, the depth
// limit, and error transmission from the lexer.
func TestYAMLParser_Structure(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		maxDepth int // 0 → 10
		wantErr  bool
		check    func(t *testing.T, root *Value)
	}{
		{
			name:  "simple nested map",
			input: "database:\n  host: localhost\n  port: 5432",
			check: func(t *testing.T, root *Value) {
				db := root.Map["database"]
				if db == nil || db.Type != ValueTypeMap {
					t.Fatal("expected 'database' map")
				}
				if db.Map["host"].Scalar != "localhost" {
					t.Errorf("database.host = %q, want %q", db.Map["host"].Scalar, "localhost")
				}
				if db.Map["port"].Scalar != "5432" {
					t.Errorf("database.port = %q, want %q", db.Map["port"].Scalar, "5432")
				}
			},
		},
		{
			name:  "array of scalars",
			input: "items:\n  - one\n  - two\n  - three",
			check: func(t *testing.T, root *Value) {
				items := root.Map["items"]
				if items == nil || items.Type != ValueTypeArray {
					t.Fatal("expected 'items' array")
				}
				expected := []string{"one", "two", "three"}
				if len(items.Array) != len(expected) {
					t.Fatalf("items length = %d, want %d", len(items.Array), len(expected))
				}
				for i, exp := range expected {
					if items.Array[i].Scalar != exp {
						t.Errorf("items[%d] = %q, want %q", i, items.Array[i].Scalar, exp)
					}
				}
			},
		},
		{
			name:  "array of maps",
			input: "servers:\n  - host: server1\n    port: 8080\n  - host: server2\n    port: 9090",
			check: func(t *testing.T, root *Value) {
				servers := root.Map["servers"]
				if servers == nil || servers.Type != ValueTypeArray {
					t.Fatal("expected 'servers' array")
				}
				if len(servers.Array) != 2 {
					t.Fatalf("servers length = %d, want 2", len(servers.Array))
				}
				want := [2]struct{ host, port string }{{"server1", "8080"}, {"server2", "9090"}}
				for i, w := range want {
					srv := servers.Array[i]
					if srv.Type != ValueTypeMap {
						t.Fatalf("servers[%d] type = %v, want ValueTypeMap", i, srv.Type)
					}
					if srv.Map["host"].Scalar != w.host {
						t.Errorf("servers[%d].host = %q, want %q", i, srv.Map["host"].Scalar, w.host)
					}
					if srv.Map["port"].Scalar != w.port {
						t.Errorf("servers[%d].port = %q, want %q", i, srv.Map["port"].Scalar, w.port)
					}
				}
			},
		},
		{
			name:  "key with empty value",
			input: "key:",
			check: func(t *testing.T, root *Value) {
				if got := root.Map["key"]; got == nil || got.Scalar != "" {
					t.Errorf("key = %v, want an empty scalar", got)
				}
			},
		},
		{
			name:  "empty document yields empty root map",
			input: "",
			check: func(t *testing.T, root *Value) {
				if root.Type != ValueTypeMap {
					t.Errorf("result type = %v, want ValueTypeMap", root.Type)
				}
				if len(root.Map) != 0 {
					t.Errorf("result map length = %d, want 0", len(root.Map))
				}
			},
		},
		{
			name:  "document start then content",
			input: "---\nkey: value",
			check: func(t *testing.T, root *Value) {
				if root.Map["key"].Scalar != "value" {
					t.Errorf("key = %q, want %q", root.Map["key"].Scalar, "value")
				}
			},
		},
		{
			name:  "multiple sibling keys",
			input: "key1: value1\nkey2: value2\nkey3: value3",
			check: func(t *testing.T, root *Value) {
				if len(root.Map) != 3 {
					t.Fatalf("result map length = %d, want 3 (keys: %v)", len(root.Map), iyValueKeys(root.Map))
				}
				expected := map[string]string{
					"key1": "value1",
					"key2": "value2",
					"key3": "value3",
				}
				for key, exp := range expected {
					if root.Map[key].Scalar != exp {
						t.Errorf("result[%q] = %q, want %q", key, root.Map[key].Scalar, exp)
					}
				}
			},
		},
		{
			// Parser-level quoting pin: the escape is decoded by the lexer
			// (pinned in yaml_lexer_test.go) and scalarFromToken must copy
			// the token's IsQuoted flag onto the Value — quoted scalars are
			// exempt from null/bool/number coercion downstream.
			name:  "quoted value keeps escapes and the quoting flag",
			input: `key: "line1\nline2"`,
			check: func(t *testing.T, root *Value) {
				v := root.Map["key"]
				if v == nil || v.Type != ValueTypeScalar || !v.Quoted {
					t.Fatalf("key = %v, want a quoted scalar", v)
				}
				if v.Scalar != "line1\nline2" {
					t.Errorf("key = %q, want %q", v.Scalar, "line1\nline2")
				}
			},
		},
		{
			// PIN (column-based nesting): one space of indentation is
			// strictly deeper than the parent's column 0, so "sub" nests
			// under "key". The old width/2 truncation treated it as the
			// same level, silently re-parenting "sub" as a root sibling.
			name:  "one-space indent nests under the parent",
			input: "key:\n sub: v",
			check: func(t *testing.T, root *Value) {
				if len(root.Map) != 1 {
					t.Fatalf("root has %d keys, want 1 (keys: %v)", len(root.Map), iyValueKeys(root.Map))
				}
				key := root.Map["key"]
				if key == nil || key.Type != ValueTypeMap {
					t.Fatalf("key = %v, want a nested map", key)
				}
				if got := key.Map["sub"]; got == nil || got.Scalar != "v" {
					t.Errorf("key.sub = %v, want scalar \"v\"", got)
				}
			},
		},
		{
			// parseDocument/parseNestedValue use depth >= maxDepth, so
			// nesting exactly AT the limit still succeeds.
			name:     "nesting exactly at maxDepth succeeds",
			input:    "a:\n  b: v",
			maxDepth: 2,
			check: func(t *testing.T, root *Value) {
				a := root.Map["a"]
				if a == nil || a.Map["b"] == nil || a.Map["b"].Scalar != "v" {
					t.Errorf("a.b = %v, want \"v\"", a)
				}
			},
		},
		{
			// ...and one level beyond the limit errors out.
			name:     "nesting one beyond maxDepth errors",
			input:    "a:\n  b:\n    c: v",
			maxDepth: 2,
			wantErr:  true,
		},
		{
			name:     "nesting beyond a low maxDepth errors",
			input:    "a:\n  b:\n    c:\n      d:\n        e: value",
			maxDepth: 2,
			wantErr:  true,
		},
		{
			// Error transmission: a lexer failure (unterminated quoted
			// string) must surface as a ParseYAML error, never be silently
			// parsed. This is the single lexer-error case at parser level;
			// the full lexer error matrix lives in yaml_lexer_test.go.
			name:    "lexer error propagates through ParseYAML",
			input:   `key: "unterminated`,
			wantErr: true,
		},
		{
			name:  "key with comment then nested map",
			input: "parent:\n  # a comment\n  child: value",
			check: func(t *testing.T, root *Value) {
				parent := root.Map["parent"]
				if parent == nil || parent.Map["child"] == nil {
					t.Fatal("expected parent.child")
				}
				if got := parent.Map["child"].Scalar; got != "value" {
					t.Errorf("parent.child = %q, want %q", got, "value")
				}
			},
		},
		{
			name:  "key with comment and blank line then nested map",
			input: "parent: # trailing comment\n\n  child: value",
			check: func(t *testing.T, root *Value) {
				parent := root.Map["parent"]
				if parent == nil || parent.Map["child"] == nil {
					t.Fatal("expected parent.child after comment and blank line")
				}
			},
		},
		{
			name:  "comment after key with scalar sibling",
			input: "key: # just a comment\nother: value",
			check: func(t *testing.T, root *Value) {
				if root.Map["other"] == nil || root.Map["other"].Scalar != "value" {
					t.Errorf("other = %v, want value", root.Map["other"])
				}
			},
		},
		{
			name:  "blank lines and comment before nested value",
			input: "parent:\n\n  # inner comment\n  child: value",
			check: func(t *testing.T, root *Value) {
				parent := root.Map["parent"]
				if parent == nil || parent.Map["child"] == nil {
					t.Fatal("expected parent.child after blank lines and comment")
				}
			},
		},
		{
			// A comment-only nested block leaves the key with an empty
			// (null) scalar, and the following dedented sibling key is
			// recovered — previously the sibling was silently dropped
			// because parseNestedValue left the closing Dedent unconsumed,
			// making the enclosing map end its own scope early.
			name:  "comment-only nested value recovers dedented sibling",
			input: "key:\n  # only a comment\nother: value",
			check: func(t *testing.T, root *Value) {
				key := root.Map["key"]
				if key == nil || key.Type != ValueTypeScalar || key.Scalar != "" {
					t.Errorf("key = %v, want an empty scalar", key)
				}
				other := root.Map["other"]
				if other == nil || other.Scalar != "value" {
					t.Errorf("other = %v, want value", other)
				}
				if len(root.Map) != 2 {
					t.Errorf("root has %d keys, want 2", len(root.Map))
				}
			},
		},
		{
			name:  "key with empty value then nested scalar",
			input: "key:\n  value",
			check: func(t *testing.T, root *Value) {
				key := root.Map["key"]
				if key == nil {
					t.Fatal("expected 'key'")
				}
				if key.Type != ValueTypeScalar || key.Scalar != "value" {
					t.Errorf("key = %v, want the nested scalar \"value\"", key)
				}
			},
		},
		{
			name:  "nested map followed by sibling key",
			input: "root:\n  inner: val\nkey2: val2",
			check: func(t *testing.T, root *Value) {
				if len(root.Map) != 2 {
					t.Errorf("expected 2 root keys, got %d", len(root.Map))
				}
			},
		},
		{
			name:  "nested map with dedent to sibling",
			input: "outer:\n  inner:\n    deep: val\n  sibling: val2",
			check: func(t *testing.T, root *Value) {
				outer := root.Map["outer"]
				if outer == nil || outer.Type != ValueTypeMap {
					t.Fatal("expected outer map")
				}
				if outer.Map["sibling"] == nil {
					t.Error("expected sibling key after dedent")
				}
			},
		},
		{
			name:  "nested value at EOF",
			input: "parent:\n  child:",
			check: func(t *testing.T, root *Value) {
				child := root.Map["parent"].Map["child"]
				if child == nil || child.Scalar != "" {
					t.Error("expected empty child value at EOF")
				}
			},
		},
		{
			name:  "array item at EOF",
			input: "items:\n  -",
			check: func(t *testing.T, root *Value) {
				items := root.Map["items"]
				if items == nil || items.Type != ValueTypeArray {
					t.Fatal("expected items array")
				}
			},
		},
		{
			name:  "array item newline then non-indented sibling",
			input: "items:\n  -\nother: value",
			check: func(t *testing.T, root *Value) {
				if root.Map["other"] == nil || root.Map["other"].Scalar != "value" {
					t.Errorf("other = %v, want value", root.Map["other"])
				}
			},
		},
		{
			// Nested-dash arrays keep every row: "- - a / - b" builds one
			// inner array per outer item. Previously only the first row was
			// represented (flattened as [empty-array, "a", "b"]) and later
			// rows were dropped entirely.
			name:  "array of nested arrays keeps both rows",
			input: "matrix:\n  - - a\n    - b\n  - - c\n    - d",
			check: func(t *testing.T, root *Value) {
				matrix := root.Map["matrix"]
				if matrix == nil || matrix.Type != ValueTypeArray {
					t.Fatal("expected matrix array")
				}
				if len(matrix.Array) != 2 {
					t.Fatalf("matrix has %d items, want 2", len(matrix.Array))
				}
				wantRows := [][]string{{"a", "b"}, {"c", "d"}}
				for i, want := range wantRows {
					row := matrix.Array[i]
					if row.Type != ValueTypeArray || len(row.Array) != len(want) {
						t.Fatalf("matrix[%d] = %v, want an array of %d scalars", i, row, len(want))
					}
					for j, w := range want {
						if got := row.Array[j]; got.Type != ValueTypeScalar || got.Scalar != w {
							t.Errorf("matrix[%d][%d] = %q, want %q", i, j, got.Scalar, w)
						}
					}
				}
			},
		},
		{
			// Genuine continuation-line shape. The lexer does not join
			// plain-scalar continuation lines, and under column-based
			// nesting (M-013) the over-indented "y" (col 6) and the
			// mid-width trailing "- z" (col 4, net zero depth change from
			// col 6) leave a sequence item in a mapping context — the
			// parser now rejects the document instead of the previous
			// silent drop of both lines (data = [["x"]], "y" and "z" lost
			// without any signal).
			name:    "nested array direct",
			input:   "data:\n  - - x\n      y\n    - z",
			wantErr: true,
		},
		{
			name:  "array item with newline before nested map",
			input: "items:\n  -\n    key1: val1\n    key2: val2",
			check: func(t *testing.T, root *Value) {
				items := root.Map["items"]
				if items == nil || items.Type != ValueTypeArray || len(items.Array) != 1 {
					t.Fatalf("expected items array of length 1, got %v", items)
				}
				item := items.Array[0]
				if item.Type != ValueTypeMap {
					t.Fatalf("item type = %v, want ValueTypeMap", item.Type)
				}
				if item.Map["key1"] == nil || item.Map["key1"].Scalar != "val1" {
					t.Error("expected key1=val1 in array item")
				}
			},
		},
		{
			name:  "array with comment between items",
			input: "list:\n  - one\n  # middle comment\n  - two",
			check: func(t *testing.T, root *Value) {
				list := root.Map["list"]
				if list == nil || list.Type != ValueTypeArray {
					t.Fatal("expected list array")
				}
				if len(list.Array) != 2 {
					t.Errorf("list length = %d, want 2", len(list.Array))
				}
			},
		},
		{
			name:  "complex nesting (services)",
			input: "services:\n  - name: web\n    ports:\n      - 80\n      - 443\n    env:\n      PORT: \"8080\"\n  - name: db\n    ports:\n      - 5432",
			check: func(t *testing.T, root *Value) {
				services := root.Map["services"]
				if services == nil || services.Type != ValueTypeArray || len(services.Array) != 2 {
					t.Fatalf("expected services array of length 2, got %v", services)
				}
				web := services.Array[0]
				if web.Map["name"] == nil || web.Map["name"].Scalar != "web" {
					t.Error("expected first service name=web")
				}
				ports := web.Map["ports"]
				if ports == nil || ports.Type != ValueTypeArray || len(ports.Array) != 2 {
					t.Error("expected web.ports to be a 2-element array")
				}
			},
		},
		{
			// Non-ASCII text passes through the whole pipeline verbatim:
			// the tree stores the document's bytes, and case handling
			// (which is ASCII-only, see flatten_keys.go) never applies at
			// parse level.
			name:  "unicode key and value preserved",
			input: "键: 值",
			check: func(t *testing.T, root *Value) {
				v := root.Map["键"]
				if v == nil || v.Type != ValueTypeScalar || v.Scalar != "值" {
					t.Errorf("root[\"键\"] = %v, want scalar \"值\" (keys: %v)", v, iyValueKeys(root.Map))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			maxDepth := tt.maxDepth
			if maxDepth == 0 {
				maxDepth = 10
			}
			result, err := ParseYAML([]byte(tt.input), maxDepth)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseYAML() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if tt.check != nil {
				tt.check(t, result)
			}
		})
	}
}

// ============================================================================
// ParseYAML Function Tests
// ============================================================================

// (The trivial single-pair ParseYAML smoke test was removed: "key: value"
// through the full pipeline is pinned by TestYAMLParser_Structure.)

// TestParseYAML_RootSequenceErrors pins the root-sequence rejection: a
// document starting with "- " previously fell through parseMap's
// "shouldn't happen" Dash break and parsed to a SILENTLY EMPTY map — the
// whole file loaded as zero variables with no error. (JSON root arrays
// flatten to _0.._N keys; YAML root sequences error instead.)
func TestParseYAML_RootSequenceErrors(t *testing.T) {
	for _, input := range []string{
		"- a\n- b\n",
		"- a\n",
		"key: 1\n- b\n", // sequence at map level mid-document
	} {
		result, err := ParseYAML([]byte(input), 10)
		if err == nil {
			t.Errorf("ParseYAML(%q) succeeded with result %v, want an error", input, result)
			continue
		}
		if !strings.Contains(err.Error(), "mapping") {
			t.Errorf("ParseYAML(%q) error = %v, want it to name the root-mapping requirement", input, err)
		}
	}
}

// TestParseYAML_SilentDataLossErrors pins the four shapes that used to load a
// fraction of the document while reporting success: a bare scalar line, an
// unquoted ": " inside a plain value, an empty mapping key, and a value
// followed by leftover text on the same line. Each is malformed YAML (PyYAML
// rejects the middle three and parses the first as a non-mapping document,
// which this library does not support), so each must fail loudly instead of
// silently dropping data.
func TestParseYAML_SilentDataLossErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"bare scalar line in mapping", "just text here\nother: keep\n"},
		{"colon+space inside plain value", "apnews.com: Code=abc; note: keep\n"},
		{"value ending with a colon", "k: abc:\n"},
		{"empty mapping key", "\"\": v\n"},
		{"junk after a quoted value", "k: \"abc\" junk\n"},
		{"unquoted apostrophe truncates a quoted value", "k: 'it's fine'\n"},
		{"root flow collection", "{a: 1, b: 2}\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, err := ParseYAML([]byte(tt.input), 10)
			if err == nil {
				if value != nil {
					ReleaseValue(value)
				}
				t.Fatalf("ParseYAML(%q) succeeded, want an error (data would be dropped silently)", tt.input)
			}
		})
	}
}

// TestParseYAML_QuotedFormsStayLoadable pins the escape hatch: every shape
// rejected above becomes a literal value once quoted, so callers keep a
// documented fix.
func TestParseYAML_QuotedFormsStayLoadable(t *testing.T) {
	tests := []struct {
		name  string
		input string
		key   string
		want  string
	}{
		{"single-quoted colon+space", "k: 'a: b'\n", "k", "a: b"},
		{"double-quoted colon+space", "k: \"a: b\"\n", "k", "a: b"},
		{"single-quoted apostrophe", "k: 'it''s fine'\n", "k", "it's fine"},
		{"block scalar keeps content", "k: |-\n  a: b\n", "k", "a: b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, err := ParseYAML([]byte(tt.input), 10)
			if err != nil {
				t.Fatalf("ParseYAML(%q) error = %v", tt.input, err)
			}
			defer ReleaseValue(value)
			got := value.Map[tt.key]
			if got == nil || got.Scalar != tt.want {
				t.Errorf("%s = %v, want %q", tt.key, got, tt.want)
			}
		})
	}
}

// TestParseYAML_IndentedCommentKeepsSiblings pins the comment/indent fix: a
// comment-only line never changes the indent level, so an indented comment
// between two keys does not close the enclosing map and drop everything after
// it.
func TestParseYAML_IndentedCommentKeepsSiblings(t *testing.T) {
	for _, input := range []string{
		"k: v\n  # note\nb: 2\n",
		"k: v\n    # deeper note\nb: 2\n",
		"parent:\n  a: 1\n    # note\n  b: 2\nafter: 3\n",
	} {
		value, err := ParseYAML([]byte(input), 10)
		if err != nil {
			t.Fatalf("ParseYAML(%q) error = %v", input, err)
		}
		ReleaseValue(value)
	}

	value, err := ParseYAML([]byte("k: v\n  # note\nb: 2\n"), 10)
	if err != nil {
		t.Fatalf("ParseYAML() error = %v", err)
	}
	defer ReleaseValue(value)
	if value.Map["b"] == nil || value.Map["b"].Scalar != "2" {
		t.Errorf("b = %v, want 2 (a comment line must not end the mapping)", value.Map["b"])
	}
}

// ============================================================================
// Value Type Tests
// ============================================================================

// TestValueConstructors pins the exported Value constructors' field wiring:
// type, source position, and the non-nil container each container
// constructor must install.
func TestValueConstructors(t *testing.T) {
	t.Run("scalar", func(t *testing.T) {
		v := NewScalarValue("test", 1, 5)
		if v.Type != ValueTypeScalar || v.Scalar != "test" || v.Line != 1 || v.Column != 5 {
			t.Errorf("NewScalarValue() = %+v, want scalar %q at 1:5", v, "test")
		}
	})

	t.Run("map", func(t *testing.T) {
		v := NewMapValue(2, 10)
		if v.Type != ValueTypeMap || v.Map == nil || v.Line != 2 || v.Column != 10 {
			t.Errorf("NewMapValue() = %+v, want a non-nil map at 2:10", v)
		}
	})

	t.Run("array", func(t *testing.T) {
		v := NewArrayValue(3, 15)
		if v.Type != ValueTypeArray || v.Array == nil || v.Line != 3 || v.Column != 15 {
			t.Errorf("NewArrayValue() = %+v, want a non-nil array at 3:15", v)
		}
	})
}

// ============================================================================
// Parser Edge Cases
// ============================================================================

func TestYAMLParser_DefaultMaxDepth(t *testing.T) {
	// Test that default maxDepth is applied when 0 or negative
	lexer := newYAMLLexer([]byte("key: value"))
	tokens, err := lexer.tokenizeInto(nil)
	if err != nil {
		t.Fatalf("Tokenize() error = %v", err)
	}

	parser := NewYAMLParser(tokens, 0)
	if parser.maxDepth != 16 {
		t.Errorf("maxDepth = %d, want 16 (default, matches the root package's defaultStructuredMaxDepth)", parser.maxDepth)
	}

	parser = NewYAMLParser(tokens, -1)
	if parser.maxDepth != 16 {
		t.Errorf("maxDepth = %d, want 16 (default, matches the root package's defaultStructuredMaxDepth)", parser.maxDepth)
	}
}

// TestReleaseValue covers the nil-safe and idempotent release paths; the
// full-tree release semantics are pinned separately by
// TestReleaseValue_Nested below.
func TestReleaseValue(t *testing.T) {
	t.Run("nil is a no-op", func(t *testing.T) {
		ReleaseValue(nil) // should not panic
	})

	t.Run("scalar is cleared", func(t *testing.T) {
		v := NewScalarValue("test", 1, 1)
		ReleaseValue(v)
		if v.Scalar != "" {
			t.Error("scalar not cleared after release")
		}
	})

	t.Run("double release does not panic", func(t *testing.T) {
		v := NewScalarValue("test", 1, 1)
		ReleaseValue(v)
		ReleaseValue(v) // guarded no-op: Value.pooled blocks the second Put
	})
}

func TestReleaseValue_Nested(t *testing.T) {
	input := `
parent:
  child1: value1
  child2:
    - a
    - b
`
	value, err := ParseYAML([]byte(input), 10)
	if err != nil {
		t.Fatalf("ParseYAML() error = %v", err)
	}
	ReleaseValue(value)
	// Verify the tree holds no residual content. Small containers may be
	// retained on the pooled node for reuse (see maxPooledValueChildren);
	// the release contract is emptiness, not a nil reference.
	if len(value.Map) != 0 {
		t.Error("map not cleared after release")
	}
}

// TestYAMLParser_CurrentBeyondTokens pins the EOF sentinel contract of
// Parser.current(): exhausting the token stream must yield TokenEOF, never
// panic or read out of bounds.
func TestYAMLParser_CurrentBeyondTokens(t *testing.T) {
	p := NewYAMLParser(nil, 10)
	p.advance() // already past the (empty) token slice
	if got := p.current().Type; got != TokenEOF {
		t.Errorf("current() beyond tokens = %v, want TokenEOF", got)
	}
}

// TestYAMLParser_ZeroMaxDepthRejected covers parseDocument's depth guard,
// reachable only when the parser is constructed with a non-positive maxDepth
// (NewYAMLParser clamps public callers to a minimum of 10).
func TestYAMLParser_ZeroMaxDepthRejected(t *testing.T) {
	p := &Parser{maxDepth: 0}
	if _, err := p.Parse(); err == nil {
		t.Error("Parse() with maxDepth 0 should exceed the depth limit")
	}
}

// TestParseYAML_HashInPlainScalars pins the YAML comment rule: '#' begins a
// comment only at line start or after whitespace; '#' inside a plain scalar
// is data. Regression: the lexer truncated at any '#', corrupting values such
// as http://host/p#frag or pa#ss.
func TestParseYAML_HashInPlainScalars(t *testing.T) {
	data := []byte(`# full line comment
url: http://host/p#frag
password: pa#ss
note: value # trailing comment
`)

	result, err := ParseYAML(data, 10)
	if err != nil {
		t.Fatalf("ParseYAML() error = %v", err)
	}

	if got := result.Map["url"].Scalar; got != "http://host/p#frag" {
		t.Errorf("url = %q, want %q", got, "http://host/p#frag")
	}
	if got := result.Map["password"].Scalar; got != "pa#ss" {
		t.Errorf("password = %q, want %q", got, "pa#ss")
	}
	if got := result.Map["note"].Scalar; got != "value" {
		t.Errorf("note = %q, want %q (comment after whitespace must still be stripped)", got, "value")
	}
	if len(result.Map) != 3 {
		t.Errorf("expected exactly 3 keys (full-line comment ignored), got %d", len(result.Map))
	}
}

// TestParseYAML_HashMidTokenKey documents that a '#' inside an unquoted key
// (not preceded by whitespace) is preserved as part of the key; downstream
// key validation rejects it with an explicit error rather than the previous
// silent truncation of the key.
func TestParseYAML_HashMidTokenKey(t *testing.T) {
	result, err := ParseYAML([]byte("weird#key: v"), 10)
	if err != nil {
		t.Fatalf("ParseYAML() error = %v", err)
	}
	node := result.Map["weird#key"]
	if node == nil {
		t.Fatalf("key containing mid-token '#' was not preserved; keys: %v", iyValueKeys(result.Map))
	}
	if node.Scalar != "v" {
		t.Errorf("weird#key = %q, want %q", node.Scalar, "v")
	}
}

// mkKey/mkValue/mkDash construct tokens for the branch-level parser tests.
func mkKey(v string, indent int) Token {
	return Token{Type: TokenKey, Value: v, Indent: indent, Line: 1, Column: 1}
}

// TestYAMLParser_TokenLevelBranches drives the parser with hand-built token
// sequences that the lexer never (or rarely) emits, pinning the defensive
// branches of parseMap, parseNestedValue, and parseArray: document separators
// inside structures, dedent-by-indent, comments and newlines after keys,
// inline maps and dashes as values, and depth-limit error propagation.
func TestYAMLParser_TokenLevelBranches(t *testing.T) {
	tests := []struct {
		name    string
		tokens  []Token
		maxDep  int
		wantErr bool
		check   func(t *testing.T, root *Value)
	}{
		{
			name:   "key below expected indent ends nested map",
			tokens: []Token{mkKey("K", 0), {Type: TokenIndent, Indent: 1}, mkKey("INNER", 0), {Type: TokenValue, Value: "v"}},
			check: func(t *testing.T, root *Value) {
				if root.Map["INNER"] == nil || root.Map["INNER"].Scalar != "v" {
					t.Errorf("INNER = %v, want scalar v", root.Map["INNER"])
				}
			},
		},
		{
			name:   "comment after key at EOF yields empty scalar",
			tokens: []Token{mkKey("K", 0), {Type: TokenComment, Value: "c"}, {Type: TokenEOF}},
			check: func(t *testing.T, root *Value) {
				if root.Map["K"] == nil || root.Map["K"].Scalar != "" {
					t.Errorf("K = %v, want empty scalar", root.Map["K"])
				}
			},
		},
		{
			name:   "newline after key without indent yields empty scalar",
			tokens: []Token{mkKey("K", 0), {Type: TokenNewline}, mkKey("N", 1), {Type: TokenValue, Value: "v"}},
			check: func(t *testing.T, root *Value) {
				if root.Map["K"] == nil || root.Map["K"].Scalar != "" {
					t.Errorf("K = %v, want empty scalar (no indent token)", root.Map["K"])
				}
			},
		},
		{
			name:   "dash directly after key parses as array value",
			tokens: []Token{mkKey("K", 0), {Type: TokenDash, Indent: 1}, {Type: TokenValue, Value: "a"}},
			check: func(t *testing.T, root *Value) {
				if root.Map["K"] == nil || root.Map["K"].Type != ValueTypeArray || len(root.Map["K"].Array) != 1 {
					t.Errorf("K = %v, want single-element array", root.Map["K"])
				}
			},
		},
		{
			// A second key on the SAME line means the plain scalar carried a
			// ": " of its own ("k: a: b"), which YAML rejects; the parser must
			// not turn one value into two entries.
			name:    "second key on the same line is an error",
			tokens:  []Token{mkKey("K", 0), mkKey("N", 0), {Type: TokenValue, Value: "v"}},
			wantErr: true,
		},
		{
			name:   "EOF right after key indent yields empty scalar",
			tokens: []Token{mkKey("K", 0), {Type: TokenIndent, Indent: 1}},
			check: func(t *testing.T, root *Value) {
				if root.Map["K"] == nil || root.Map["K"].Scalar != "" {
					t.Errorf("K = %v, want empty scalar at EOF", root.Map["K"])
				}
			},
		},
		{
			name:   "comments between key and nested map",
			tokens: []Token{mkKey("K", 0), {Type: TokenComment, Value: "c1"}, {Type: TokenNewline}, {Type: TokenIndent, Indent: 1}, mkKey("N", 1), {Type: TokenValue, Value: "v"}},
			check: func(t *testing.T, root *Value) {
				k := root.Map["K"]
				if k == nil || k.Map["N"] == nil || k.Map["N"].Scalar != "v" {
					t.Errorf("K = %v, want nested map with N=v after comments", k)
				}
			},
		},
		{
			// parseNestedValue yields an empty scalar for the unknown token
			// (defensive branch: TokenColon is never emitted by the lexer),
			// but the token itself is then still pending at mapping level —
			// which is now an error instead of a silent skip, so no entry can
			// disappear without a signal.
			name:    "unexpected token in nested value is an error",
			tokens:  []Token{mkKey("K", 0), {Type: TokenIndent, Indent: 1}, {Type: TokenColon}, {Type: TokenEOF}},
			wantErr: true,
		},
		{
			// The token stream holds a value where the mapping expects an
			// entry; the parser used to skip it, dropping data silently.
			name:    "stray value token in mapping context is an error",
			tokens:  []Token{mkKey("K", 0), {Type: TokenValue, Value: "v"}, {Type: TokenValue, Value: "stray"}},
			wantErr: true,
		},
		{
			name:   "dash then EOF yields array with empty scalar",
			tokens: []Token{mkKey("K", 0), {Type: TokenDash, Indent: 1}},
			check: func(t *testing.T, root *Value) {
				k := root.Map["K"]
				if k == nil || k.Type != ValueTypeArray || len(k.Array) != 1 || k.Array[0].Scalar != "" {
					t.Errorf("K = %v, want array with one empty scalar", k)
				}
			},
		},
		{
			name:   "indent directly after dash parses nested item",
			tokens: []Token{mkKey("K", 0), {Type: TokenDash, Indent: 1}, {Type: TokenIndent, Indent: 2}, mkKey("N", 2), {Type: TokenValue, Value: "v"}},
			check: func(t *testing.T, root *Value) {
				k := root.Map["K"]
				if k == nil || k.Type != ValueTypeArray || len(k.Array) != 1 {
					t.Fatalf("K = %v, want one array item", k)
				}
				if k.Array[0].Map["N"] == nil {
					t.Errorf("array item = %v, want a map with N", k.Array[0])
				}
			},
		},
		{
			name:   "nested dash chain exceeds depth limit",
			tokens: []Token{mkKey("K", 0), {Type: TokenDash, Indent: 1}, {Type: TokenDash, Indent: 2}, {Type: TokenDash, Indent: 3}},
			maxDep: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			maxDepth := tt.maxDep
			if maxDepth == 0 {
				maxDepth = 10
			}
			p := NewYAMLParser(tt.tokens, maxDepth)
			root, err := p.Parse()
			if tt.maxDep != 0 {
				// Depth-limit case: expect an error.
				if err == nil {
					t.Fatal("Parse() error = nil, want depth-limit error")
				}
				return
			}
			if tt.wantErr {
				if err == nil {
					t.Fatal("Parse() error = nil, want an error for the malformed mapping")
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			tt.check(t, root)
		})
	}
}

// TestYAMLParser_DocumentStartTerminatesNested pinpoints the token-level
// behavior the former TokenLevelBranches rows covered: a nested map or
// array ends CLEANLY on a '---' separator (the separator is left as the
// current token and later keys are not consumed into the nested value).
// Through Parse() such input is now a hard multi-document error (see
// TestYAMLParser_Structure), so this drives parseMap directly.
func TestYAMLParser_DocumentStartTerminatesNested(t *testing.T) {
	t.Run("map", func(t *testing.T) {
		p := NewYAMLParser([]Token{
			mkKey("K", 0), {Type: TokenIndent, Indent: 1}, mkKey("N", 1),
			{Type: TokenValue, Value: "v"}, {Type: TokenDocumentStart},
			mkKey("AFTER", 0), {Type: TokenValue, Value: "w"},
		}, 10)
		root, err := p.parseMap(0, 0)
		if err != nil {
			t.Fatalf("parseMap() error = %v", err)
		}
		k := root.Map["K"]
		if k == nil || k.Type != ValueTypeMap || k.Map["N"] == nil || k.Map["N"].Scalar != "v" {
			t.Fatalf("K = %v, want nested map with N=v (terminated at document start)", k)
		}
		if root.Map["AFTER"] != nil {
			t.Errorf("AFTER was consumed into the first document; want it past the separator")
		}
		if p.current().Type != TokenDocumentStart {
			t.Errorf("current token = %v, want TokenDocumentStart left unconsumed", p.current().Type)
		}
	})

	t.Run("array", func(t *testing.T) {
		p := NewYAMLParser([]Token{
			mkKey("K", 0), {Type: TokenDash, Indent: 1}, {Type: TokenValue, Value: "a"},
			{Type: TokenDocumentStart},
		}, 10)
		root, err := p.parseMap(0, 0)
		if err != nil {
			t.Fatalf("parseMap() error = %v", err)
		}
		k := root.Map["K"]
		if k == nil || k.Type != ValueTypeArray || len(k.Array) != 1 || k.Array[0].Scalar != "a" {
			t.Errorf("K = %v, want array with one element (terminated at document start)", k)
		}
	})
}

// TestYAMLParser_BlockScalars pins GEN-001 block scalar support: literal
// (|) and folded (>) scalars with all three chomping indicators, explicit
// indentation, nested keys after the block, and the error paths (header
// with content, bad explicit indent).
func TestYAMLParser_BlockScalars(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"literal clip keeps one trailing newline",
			"cert: |\n  -----BEGIN-----\n  abc\nnext: 1\n", "-----BEGIN-----\nabc\n"},
		{"literal strip drops the trailing newline",
			"cert: |-\n  a\n  b\n", "a\nb"},
		{"literal keep keeps blank lines",
			"cert: |+\n  a\n\n\n", "a\n\n\n"},
		// PIN (keep chomping, zero content lines): the trailing blanks ARE
		// the content — the conditional content-terminator newline must not
		// double-count them (was "\n\n" for one blank; matches yaml.v3).
		{"keep with only blank lines",
			"v: |+\n\nb: 2\n", "\n"},
		{"keep with several blank lines only",
			"v: |+\n\n\n\nb: 2\n", "\n\n\n"},
		{"empty literal block",
			"cert: |\nnext: 1\n", ""},
		// PIN (clip at EOF, no final break): clip preserves the final line
		// break only when one exists — a content line running into EOF
		// stays unbroken (yaml.v3/libyaml behavior; was "a\n").
		{"literal clip at EOF without trailing newline",
			"cert: |\n  a", "a"},
		{"literal strip at EOF without trailing newline",
			"cert: |-\n  a", "a"},
		{"literal keep at EOF without trailing newline",
			"cert: |+\n  a", "a"},
		{"folded clip at EOF without trailing newline",
			"v: >\n  a", "a"},
		{"folded keep at EOF without trailing newline",
			"v: >+\n  a", "a"},
		{"clip at EOF after blank content line",
			"v: |\n  a\n\n", "a\n"},
		{"extra indentation beyond the block indent is content",
			"v: |\n    a\n      b\n    c\n", "a\n  b\nc\n"},
		{"blank line inside the block is content",
			"v: |\n  a\n\n  b\n", "a\n\nb\n"},
		{"header comment is not content",
			"v: | # cert\n  a\n", "a\n"},
		{"folded joins lines with spaces",
			"v: >\n  a\n  b\n", "a b\n"},
		{"folded blank line becomes a newline",
			"v: >\n  a\n\n  b\n", "a\nb\n"},
		{"folded strip",
			"v: >-\n  a\n  b\n", "a b"},
		{"folded keep",
			"v: >+\n  a\n\n", "a\n\n"},
		{"explicit indentation indicator",
			"v: |2\n   a\n", " a\n"},
		// PIN (indicator order): YAML 1.2 allows chomping and indentation
		// indicators in either order; |2- used to degrade to a literal
		// "|2-" string.
		{"indent-then-chomp order",
			"v: |2-\n   a\n", " a"},
		{"chomp-then-indent order",
			"v: |-2\n   a\n", " a"},
		{"block under a nested key",
			"top:\n  cert: |\n    line1\n    line2\n  sibling: v\n", "line1\nline2\n"},
		// CR/CRLF line-ending rows live in TestYAMLParser_CRLineEndings.
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := ParseYAMLWithPolicy([]byte(tt.input), 10, DuplicateKeyInherit)
			if err != nil {
				t.Fatalf("ParseYAML() error = %v", err)
			}
			// Locate the value: top-level "cert"/"v", or top.cert.
			v := root.Map["cert"]
			if v == nil {
				v = root.Map["v"]
			}
			if v == nil {
				if top := root.Map["top"]; top != nil {
					v = top.Map["cert"]
				}
			}
			if v == nil {
				t.Fatalf("value key not found (root: %v)", iyValueKeys(root.Map))
			}
			if v.Scalar != tt.want {
				t.Errorf("block scalar = %q, want %q", v.Scalar, tt.want)
			}
			if !v.Quoted {
				t.Error("block scalar value is not quoted (must flatten verbatim)")
			}
		})
	}

	// Sibling keys after the block still parse.
	root, err := ParseYAMLWithPolicy([]byte("cert: |\n  body\nnext: 1\n"), 10, DuplicateKeyInherit)
	if err != nil {
		t.Fatalf("ParseYAML() error = %v", err)
	}
	if root.Map["next"] == nil || root.Map["next"].Scalar != "1" {
		t.Errorf("next = %v, want 1 (sibling after block)", root.Map["next"])
	}

	// A header with content on the same line is a plain scalar, not a block.
	root, err = ParseYAMLWithPolicy([]byte("v: | text\n"), 10, DuplicateKeyInherit)
	if err != nil {
		t.Fatalf("ParseYAML() error = %v", err)
	}
	if root.Map["v"].Scalar != "| text" {
		t.Errorf("v = %q, want plain scalar %q", root.Map["v"].Scalar, "| text")
	}

	// Explicit indentation deeper than the content: loud error.
	if _, err := ParseYAMLWithPolicy([]byte("v: |4\n  a\n"), 10, DuplicateKeyInherit); err == nil {
		t.Error("ParseYAML() = nil error, want indentation error for explicit |4 with 2-space content")
	}
}

// TestYAMLParser_MultiDocumentErrors pins the GEN-001 multi-document error
// through the public parse entry: leading separators are fine, a second
// document is a hard error, and the message names the separator.
func TestYAMLParser_MultiDocumentErrors(t *testing.T) {
	if _, err := ParseYAMLWithPolicy([]byte("---\na: 1\n"), 10, DuplicateKeyInherit); err != nil {
		t.Fatalf("leading separator: ParseYAML() error = %v", err)
	}
	_, err := ParseYAMLWithPolicy([]byte("a: 1\n---\nb: 2\n"), 10, DuplicateKeyInherit)
	if err == nil {
		t.Fatal("second document: ParseYAML() = nil, want multi-document error")
	}
	var yamlErr *YAMLError
	if !errors.As(err, &yamlErr) || !strings.Contains(yamlErr.Message, "multiple YAML documents") {
		t.Errorf("error = %v, want a YAMLError naming multiple documents", err)
	}
}

// TestYAMLParser_ParseNestedValueIndentEntry covers the indent-consumption
// branch at the head of parseNestedValue, reachable only when the parser is
// handed a token stream whose current token is an indent at entry.
func TestYAMLParser_ParseNestedValueIndentEntry(t *testing.T) {
	p := NewYAMLParser([]Token{{Type: TokenIndent, Indent: 1}, mkKey("N", 1), {Type: TokenValue, Value: "v"}}, 10)
	v, err := p.parseNestedValue(1, 1)
	if err != nil {
		t.Fatalf("parseNestedValue() error = %v", err)
	}
	if v == nil || v.Map["N"] == nil {
		t.Errorf("parseNestedValue() = %v, want map with N", v)
	}
}

// TestContainerValuePooledReuse pins the pool-reuse branch for both container
// kinds: a pooled Value carrying a non-nil Array is reset via truncation, and
// one carrying a non-nil Map (only reachable via a seeded pool entry —
// ReleaseValue nils Map before returning values) is reused with its stale
// entries cleared.
func TestContainerValuePooledReuse(t *testing.T) {
	t.Run("array drops stale elements", func(t *testing.T) {
		valuePool.Put(&Value{Array: []*Value{NewScalarValue("stale", 1, 1)}})

		v := NewArrayValue(1, 1)
		if v.Type != ValueTypeArray {
			t.Fatalf("NewArrayValue() type = %v, want ValueTypeArray", v.Type)
		}
		if len(v.Array) != 0 {
			t.Errorf("reused Array length = %d, want 0 (stale elements must be dropped)", len(v.Array))
		}
	})

	t.Run("map clears stale entries", func(t *testing.T) {
		valuePool.Put(&Value{Map: map[string]*Value{"stale": NewScalarValue("stale", 1, 1)}})

		v := NewMapValue(1, 1)
		if v.Type != ValueTypeMap {
			t.Fatalf("NewMapValue() type = %v, want ValueTypeMap", v.Type)
		}
		if len(v.Map) != 0 {
			t.Errorf("reused Map length = %d, want 0 (stale entries must be cleared)", len(v.Map))
		}
	})
}

// ============================================================================
// Tier A subset-hardening regression tests
// ============================================================================

// TestYAMLParser_InlineScalarThenDeeperLineRejected pins the fail-loud guard
// for invalid YAML nesting. A mapping entry with an inline scalar value
// followed by a more-indented line (or a scalar sequence item followed by a
// more-indented mapping line) previously hoisted the block one level up and
// silently dropped every sibling after its dedent — including the whole tail
// of the document. All of these must error now.
func TestYAMLParser_InlineScalarThenDeeperLineRejected(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"anchor-less typo shape drops its tail", "defaults: d\n  host: x\nlast: v\n"},
		{"quoted inline scalar, same shape", "defaults: \"v\"\n  host: x\nlast: v\n"},
		{"minimal scalar-then-indent", "a: 1\n  b: 2\n"},
		{"scalar sequence item then deeper mapping line", "list:\n  - a\n    b: 1\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseYAMLWithPolicy([]byte(tt.input), 10, DuplicateKeyInherit)
			if err == nil {
				t.Errorf("ParseYAML(%q) = nil error, want nesting error (was a silent hoist/truncation)", tt.input)
			}
		})
	}
}

// TestYAMLParser_ZeroIndentAndSameIndentSequences pins the sequence-as-value
// layouts that previously failed with "sequence item not allowed in mapping
// context": the dash at the key's own column (zero-indent form) and at a
// nested key's deeper column, sequences of maps (the k8s-manifest shape,
// keys deeper than the dash but level with each other), and a sibling key
// after the sequence (the indent guards must not swallow it).
func TestYAMLParser_ZeroIndentAndSameIndentSequences(t *testing.T) {
	tests := []struct {
		name  string
		input string
		check func(t *testing.T, root *Value)
	}{
		{
			name:  "zero-indent scalar sequence",
			input: "list:\n- a\n- b\n",
			check: func(t *testing.T, root *Value) {
				list := root.Map["list"]
				if list == nil || list.Type != ValueTypeArray || len(list.Array) != 2 ||
					list.Array[0].Scalar != "a" || list.Array[1].Scalar != "b" {
					t.Fatalf("list = %v, want [a b]", list)
				}
			},
		},
		{
			name:  "same-indent sequence under a nested key",
			input: "outer:\n  m:\n  - a\n  - b\n",
			check: func(t *testing.T, root *Value) {
				m := root.Map["outer"]
				if m == nil || m.Map["m"] == nil || len(m.Map["m"].Array) != 2 {
					t.Fatalf("outer.m = %v, want [a b]", m)
				}
			},
		},
		{
			name:  "zero-indent sequence of maps",
			input: "items:\n- name: x\n  port: 1\n- name: y\n",
			check: func(t *testing.T, root *Value) {
				items := root.Map["items"]
				if items == nil || len(items.Array) != 2 || items.Array[1].Map["name"] == nil {
					t.Fatalf("items = %v, want two item maps", items)
				}
			},
		},
		{
			// Absorbed from the former TestYAMLParser_ValidNestingStillAccepted:
			// sequence-item maps keep their entries AND a sibling key after the
			// dedent survives.
			name:  "zero-indent map sequence with trailing sibling",
			input: "items:\n- name: x\n  port: 1\nlast: v\n",
			check: func(t *testing.T, root *Value) {
				items := root.Map["items"]
				if items == nil || items.Type != ValueTypeArray || len(items.Array) != 1 ||
					items.Array[0].Map["port"] == nil {
					t.Fatalf("items = %v, want one item map with name and port", items)
				}
				if root.Map["last"] == nil || root.Map["last"].Scalar != "v" {
					t.Errorf("last = %v, want v (sibling after the sequence must survive)", root.Map["last"])
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := ParseYAML([]byte(tt.input), 10)
			if err != nil {
				t.Fatalf("ParseYAML(%q) error = %v", tt.input, err)
			}
			defer ReleaseValue(root)
			tt.check(t, root)
		})
	}
}

// TestYAMLParser_SameLineKeyDashRejected pins that a block-sequence dash in
// the value slot of a mapping entry ("key: - item") errors instead of
// silently loading an array (real YAML: "block sequence entries are not
// allowed in this context"), while the legitimate same-line dash layouts —
// nested sequences ("- - x") and a sequence after a document marker
// ("--- - x") — keep parsing.
func TestYAMLParser_SameLineKeyDashRejected(t *testing.T) {
	for _, doc := range []string{
		"a: - x\n",
		"a: -\n",
		"a:  - x\n", // multiple spaces between colon and dash
	} {
		if _, err := ParseYAML([]byte(doc), 10); err == nil {
			t.Errorf("ParseYAML(%q) = nil error, want same-line key dash rejection", doc)
		}
	}
	var yamlErr *YAMLError
	if _, err := ParseYAML([]byte("a: - x\n"), 10); !errors.As(err, &yamlErr) {
		t.Fatalf("error type = %T, want *YAMLError", err)
	} else if !strings.Contains(err.Error(), "same line as its mapping key") {
		t.Errorf("error = %v, want the same-line-key message", err)
	}

	// Legitimate same-line dash: a nested sequence item ("- - x") inside a
	// document (the root itself must be a mapping).
	root, err := ParseYAML([]byte("a:\n  - - x\n"), 10)
	if err != nil {
		t.Fatalf("nested same-line sequence: ParseYAML() error = %v", err)
	}
	inner := root.Map["a"]
	if inner == nil || inner.Type != ValueTypeArray || len(inner.Array) != 1 ||
		inner.Array[0].Type != ValueTypeArray || inner.Array[0].Array[0].Scalar != "x" {
		t.Errorf("a = %v, want [[x]]", inner)
	}

	// The dash-after-key layouts that must keep working: next line at the
	// key's column and next line indented.
	if _, err := ParseYAML([]byte("a:\n- x\n"), 10); err != nil {
		t.Errorf("next-line zero-indent sequence: ParseYAML() error = %v", err)
	}
	if _, err := ParseYAML([]byte("a:\n  - x\n"), 10); err != nil {
		t.Errorf("next-line indented sequence: ParseYAML() error = %v", err)
	}

	// A dash glued to content is a plain scalar, not a sequence marker.
	root, err = ParseYAML([]byte("a: -x\n"), 10)
	if err != nil {
		t.Fatalf("glued dash scalar: ParseYAML() error = %v", err)
	}
	if root.Map["a"] == nil || root.Map["a"].Scalar != "-x" {
		t.Errorf("a = %v, want -x", root.Map["a"])
	}
}

// TestYAMLParser_DocumentEndMarker pins '...' handling: it terminates a
// document without error in the single-document path, and the content-after-
// end case is still rejected (a new document requires an explicit '---').
func TestYAMLParser_DocumentEndMarker(t *testing.T) {
	root, err := ParseYAML([]byte("a: 1\n...\n"), 10)
	if err != nil {
		t.Fatalf("ParseYAML() error = %v", err)
	}
	if root.Map["a"] == nil || root.Map["a"].Scalar != "1" {
		t.Errorf("a = %v, want 1", root.Map["a"])
	}

	if _, err := ParseYAML([]byte("a: 1\n...\nb: 2\n"), 10); err == nil {
		t.Error("content after '...' without '---': ParseYAML() = nil error, want error")
	}
}

// TestYAMLParser_ParseDocuments drives the multi-document parse entry:
// document order, '...' terminators, and skipping of empty documents.
// The caller owns the returned trees (ReleaseValue each).
func TestYAMLParser_ParseDocuments(t *testing.T) {
	values, err := ParseYAMLDocuments([]byte("a: 1\n---\nb: 2\n...\n---\n---\nc: 3\n"), 10, DuplicateKeyInherit)
	if err != nil {
		t.Fatalf("ParseYAMLDocuments() error = %v", err)
	}
	if len(values) != 3 {
		t.Fatalf("document count = %d, want 3 (empty documents skipped)", len(values))
	}
	want := []string{"a", "b", "c"}
	for i, key := range want {
		if values[i].Map[key] == nil {
			t.Errorf("document %d: want key %q, got %v", i, key, iyValueKeys(values[i].Map))
		}
	}
	for _, v := range values {
		ReleaseValue(v)
	}

	values, err = ParseYAMLDocuments([]byte(""), 10, DuplicateKeyInherit)
	if err != nil {
		t.Fatalf("ParseYAMLDocuments(empty) error = %v", err)
	}
	if len(values) != 0 {
		t.Errorf("ParseYAMLDocuments(empty) = %d documents, want 0", len(values))
	}

	// A root sequence in the SECOND document is still an error.
	if _, err := ParseYAMLDocuments([]byte("a: 1\n---\n- x\n"), 10, DuplicateKeyInherit); err == nil {
		t.Error("root sequence in document 2: ParseYAMLDocuments() = nil error, want error")
	}
}

// TestYAMLParser_MultiDocPrescanBounded pins the per-document cost of the
// root-map pre-size scan: it must walk only the CURRENT document's tokens,
// not the whole stream's. The whole-stream scan made multi-document parsing
// quadratic (every document's parseMap re-walked every token), and the
// cross-document root-key count inflated every root map's allocation. The
// time bound is generous (linear parsing of this input is ~milliseconds)
// but fails hard under the quadratic behavior (tens of seconds).
func TestYAMLParser_MultiDocPrescanBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("timing-bound regression test")
	}
	input := make([]byte, 0, 20000*8)
	for i := 0; i < 20000; i++ {
		input = append(input, "---\na: 1\n"...)
	}
	start := time.Now()
	values, err := ParseYAMLDocuments(input, 10, DuplicateKeyInherit)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ParseYAMLDocuments() error = %v", err)
	}
	defer func() {
		for _, v := range values {
			ReleaseValue(v)
		}
	}()
	if len(values) != 20000 {
		t.Fatalf("document count = %d, want 20000", len(values))
	}
	if elapsed > 5*time.Second {
		t.Errorf("20k documents parsed in %v — per-document scan is walking the whole stream again", elapsed)
	}
}

// TestYAMLParser_CRLineEndings is the canonical line-terminator table for
// block scalars. Lone-CR: the rest of the lexer (handleNewline, scanKey,
// scanValue) treats a lone '\r' as a line break, but the block-scalar EOL
// scan only stopped at '\n', so a CR-only file's later keys were silently
// swallowed into the scalar body. CRLF inputs must keep counting one line
// per terminator (no phantom blank per content line), and a "\r\n" blank or
// whitespace-only line must classify as content, not as an indent-0
// terminator (certificates commonly contain both; Windows files are CRLF).
func TestYAMLParser_CRLineEndings(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string // value of key "a" (clip chomping keeps one trailing \n)
	}{
		{"CR-only block scalar", "a: |\r  hello\rb: 2\r", "hello\n"},
		{"CRLF block scalar", "a: |\r\n  hello\r\n  world\r\nb: 2\r\n", "hello\nworld\n"},
		{"LF block scalar", "a: |\n  hello\nb: 2\n", "hello\n"},
		{"CRLF blank line inside the block is content", "a: |\r\n  hello\r\n\r\n  world\r\nb: 2\r\n", "hello\n\nworld\n"},
		{"CRLF whitespace-only line is content", "a: |\r\n  hello\r\n      \r\n  world\r\nb: 2\r\n", "hello\n\nworld\n"},
	}
	for _, tt := range tests {
		root, err := ParseYAMLWithPolicy([]byte(tt.input), 10, DuplicateKeyInherit)
		if err != nil {
			t.Errorf("%s: ParseYAML() error = %v", tt.name, err)
			continue
		}
		if got := root.Map["a"].Scalar; got != tt.want {
			t.Errorf("%s: a = %q, want %q", tt.name, got, tt.want)
		}
		if root.Map["b"] == nil || root.Map["b"].Scalar != "2" {
			t.Errorf("%s: key b swallowed into the block scalar (got %v)", tt.name, root.Map["b"])
		}
		ReleaseValue(root)
	}
}

// TestYAMLParser_ValuePositionDocumentMarkers pins that --- and ... are
// document markers only at the start of a line's content: in the value
// slot after "key: " they are plain scalars (real YAML treats them so).
// "a: ..." previously loaded A as an empty value (the marker was consumed
// by the parse epilogue) and "a: ---" misreported a second document.
func TestYAMLParser_ValuePositionDocumentMarkers(t *testing.T) {
	root, err := ParseYAMLWithPolicy([]byte("a: ...\nb: ---\n"), 10, DuplicateKeyInherit)
	if err != nil {
		t.Fatalf("ParseYAML() error = %v", err)
	}
	defer ReleaseValue(root)
	if got := root.Map["a"].Scalar; got != "..." {
		t.Errorf("a = %q, want %q (value-position ... is a scalar)", got, "...")
	}
	if got := root.Map["b"].Scalar; got != "---" {
		t.Errorf("b = %q, want %q (value-position --- is a scalar)", got, "---")
	}
}

// TestYAMLParser_UnicodeEscapes pins the double-quoted \u/\U escape support:
// BMP code points, surrogate pairs, and the verbatim fallback for malformed
// escapes (the contract that keeps Windows paths intact). \x stays verbatim
// by design; \u0000 is rejected like \0.
func TestYAMLParser_UnicodeEscapes(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"BMP code point", `s: "caf\u00e9"`, "café"},
		{"surrogate pair", `s: "\uD83D\uDE00"`, "\U0001F600"},
		{"eight-digit escape", `s: "\U0001F600"`, "\U0001F600"},
		{"bad hex stays verbatim", `s: "caf\u00zz"`, `caf\u00zz`},
		{"windows path stays verbatim", `s: "C:\Users\x"`, `C:\Users\x`},
		{"lone surrogate stays verbatim", `s: "\uD83D"`, `\uD83D`},
		{"x escape stays verbatim", `s: "A\x41"`, `A\x41`},
	}
	for _, tt := range tests {
		root, err := ParseYAMLWithPolicy([]byte(tt.input), 10, DuplicateKeyInherit)
		if err != nil {
			t.Errorf("%s: ParseYAML() error = %v", tt.name, err)
			continue
		}
		if got := root.Map["s"].Scalar; got != tt.want {
			t.Errorf("%s: s = %q, want %q", tt.name, got, tt.want)
		}
	}

	if _, err := ParseYAMLWithPolicy([]byte(`s: "\u0000"`), 10, DuplicateKeyInherit); err == nil {
		t.Error(`\u0000: ParseYAML() = nil error, want null-byte rejection`)
	}
}

// TestYAMLParser_AnchorAliasTagRejected pins the loud rejection of YAML
// features this parser does not implement. Previously the markers were
// stored verbatim inside the values ("&d", "*ref", "!!str 12") — silent
// corruption for any document using the real features.
func TestYAMLParser_AnchorAliasTagRejected(t *testing.T) {
	inputs := []struct {
		name  string
		input string
		feat  string
	}{
		{"anchor value", "defaults: &d\n  host: x\n", "&name"},
		{"alias value", "a: *ref\n", "*name"},
		{"tag value", "n: !!str 12\n", "!tag"},
		{"anchor key", "&a key: v\n", "&"},
		{"merge key with alias", "svc:\n  <<: *b\n", "*"},
	}
	for _, tt := range inputs {
		_, err := ParseYAMLWithPolicy([]byte(tt.input), 10, DuplicateKeyInherit)
		if err == nil {
			t.Errorf("%s: ParseYAML(%q) = nil error, want rejection of %q", tt.name, tt.input, tt.feat)
			continue
		}
		var yamlErr *YAMLError
		if !errors.As(err, &yamlErr) {
			t.Errorf("%s: error = %v, want a *YAMLError", tt.name, err)
		}
	}
}

// TestYAMLParser_IndicatorInsideValueIsData pins that the rejection only
// applies to the FIRST scalar character: '&'/'*'/'!' mid-scalar stay data.
func TestYAMLParser_IndicatorInsideValueIsData(t *testing.T) {
	root, err := ParseYAML([]byte("url: /search?q=a&b=1\nnote: a*b\n"), 10)
	if err != nil {
		t.Fatalf("ParseYAML() error = %v", err)
	}
	if got := root.Map["url"].Scalar; got != "/search?q=a&b=1" {
		t.Errorf("url = %q", got)
	}
	if got := root.Map["note"].Scalar; got != "a*b" {
		t.Errorf("note = %q", got)
	}
}

// TestYAMLDocumentStream pins the lazy document stream: documents yield one
// Next call at a time, the end of the stream is a nil Value, Release is
// idempotent, and Next after Release stays ended.
func TestYAMLDocumentStream(t *testing.T) {
	stream, err := NewYAMLDocumentStream([]byte("a: 1\n---\nb: 2\n"), 10, DuplicateKeyInherit)
	if err != nil {
		t.Fatalf("NewYAMLDocumentStream() error = %v", err)
	}

	first, err := stream.Next()
	if err != nil || first == nil || first.Map["a"] == nil {
		t.Fatalf("first Next() = (%v, %v), want document a", first, err)
	}
	ReleaseValue(first)

	second, err := stream.Next()
	if err != nil || second == nil || second.Map["b"] == nil {
		t.Fatalf("second Next() = (%v, %v), want document b", second, err)
	}
	ReleaseValue(second)

	third, err := stream.Next()
	if err != nil || third != nil {
		t.Fatalf("third Next() = (%v, %v), want nil at stream end", third, err)
	}

	stream.Release()
	stream.Release() // idempotent
	if v, err := stream.Next(); v != nil || err != nil {
		t.Errorf("Next() after Release = (%v, %v), want (nil, nil)", v, err)
	}
}

// TestParseYAML_CommentShapes drives the four comment-position shapes that
// previously misrouted tokens (each row's comment names the production branch
// it pins): a comment-only line between a dash and its item, the same-line
// dash comment, a comment after "key:" before same-column dashes, and the
// nested more-indented variant. Shared scaffolding: ParseYAML → FlattenYAML
// → flat-key presence/absence assertions (hoisted root keys must be absent).
func TestParseYAML_CommentShapes(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantFlat   map[string]string
		wantAbsent []string
	}{
		{
			// parseArray fix: a comment-only line between dash and item emits
			// no Indent token, so the item chain previously fell through to
			// the unknown-token fallback — the item silently emptied and the
			// following keys hoisted into the parent mapping as root entries.
			name:       "comment between dash and item",
			input:      "services:\n  -\n    # the web service\n    name: web\n    port: 80\n",
			wantFlat:   map[string]string{"SERVICES_0_NAME": "web", "SERVICES_0_PORT": "80"},
			wantAbsent: []string{"NAME", "PORT"},
		},
		{
			name:       "comment on the dash's own line",
			input:      "items:\n  - # first\n    x: 1\n",
			wantFlat:   map[string]string{"ITEMS_0_X": "1"},
			wantAbsent: []string{"X"},
		},
		{
			// consumeCommentsAfterKey dash routing: "key: # c" followed by
			// same-column dashes is valid YAML (PyYAML/go-yaml yield
			// key=[a b]); the helper previously only recognized a following
			// Indent token, so the key emptied and the loop failed the whole
			// document with a misleading "sequence item not allowed".
			name:     "comment after key before same-column sequence",
			input:    "key: # list of items\n- a\n- b\n",
			wantFlat: map[string]string{"KEY_0": "a", "KEY_1": "b"},
		},
		{
			name:     "comment between key and nested sequence",
			input:    "key:\n  # list\n  - a\n  - b\n",
			wantFlat: map[string]string{"KEY_0": "a", "KEY_1": "b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, err := ParseYAML([]byte(tt.input), 10)
			if err != nil {
				t.Fatalf("ParseYAML error = %v", err)
			}
			defer ReleaseValue(value)
			flat, err := FlattenYAML(value, defaultFlattenCfg())
			if err != nil {
				t.Fatalf("FlattenYAML error = %v", err)
			}
			for k, want := range tt.wantFlat {
				if flat[k] != want {
					t.Errorf("flat[%q] = %q, want %q (flat: %v)", k, flat[k], want, flat)
				}
			}
			for _, k := range tt.wantAbsent {
				if _, leaked := flat[k]; leaked {
					t.Errorf("%q hoisted to root: %v", k, flat)
				}
			}
		})
	}
}

// TestParseYAMLWithPolicy_DepthError pins the parser-side depth gate: a
// document nesting deeper than maxDepth fails loudly with a *YAMLError
// naming the depth — the flatten-side clamp (root package's
// TestUnmarshalMap_MaxDepthOneLoadsFlatDocuments) is a second, independent
// line of defense.
func TestParseYAMLWithPolicy_DepthError(t *testing.T) {
	const doc = "a:\n  b: 1\n" // one container level: exceeds maxDepth 1

	value, err := ParseYAMLWithPolicy([]byte(doc), 1, DuplicateKeyInherit)
	if err == nil {
		ReleaseValue(value)
		t.Fatal("ParseYAMLWithPolicy(maxDepth 1, nested doc) error = nil, want a depth error")
	}
	var yamlErr *YAMLError
	if !errors.As(err, &yamlErr) {
		t.Fatalf("error %v is not *YAMLError", err)
	}
	// A shallow document still passes at the same limit (the gate is depth,
	// not raw size).
	ok, err := ParseYAMLWithPolicy([]byte("flat: 1\n"), 1, DuplicateKeyInherit)
	if err != nil {
		ReleaseValue(ok)
		t.Fatalf("ParseYAMLWithPolicy(maxDepth 1, flat doc) error = %v, want nil", err)
	}
	ReleaseValue(ok)
}

// TestYAMLParser_TrailingIndentAtEOF pins that trailing indentation whitespace
// with no final newline does not reject the document: the EOF-path dedent
// carries the indent run's width (normalized to Column 1) and the parseMap
// nesting guard only fires on a real content token, so "a: 1\n   " parses
// like the same content with a final newline does.
func TestYAMLParser_TrailingIndentAtEOF(t *testing.T) {
	root, err := ParseYAMLWithPolicy([]byte("a: 1\n   "), 10, DuplicateKeyInherit)
	if err != nil {
		t.Fatalf("ParseYAML(trailing indent, no final newline) error = %v, want nil", err)
	}
	v := root.Map["a"]
	if v == nil || v.Scalar != "1" {
		t.Errorf("root[a] = %v, want scalar \"1\"", v)
	}
	ReleaseValue(root)
}

// TestYAMLParser_MultiDocStreamBoundaries pins stream-level boundaries that
// the ParseDocuments matrix misses: a comment between document content and
// its '---' boundary (nextDocument's comment skip), an array value ended by
// '...' (parseArray's document-end break), and trailing separators after the
// last document. (Comment-only nested blocks and comment lead-ins behind a
// nested key are pinned canonically by TestYAMLParser_Structure; the four
// dash/comment position shapes by TestParseYAML_CommentShapes.)
func TestYAMLParser_MultiDocStreamBoundaries(t *testing.T) {
	t.Run("comment between document and boundary", func(t *testing.T) {
		values, err := ParseYAMLDocuments([]byte("a: 1\n# between docs\n---\nb: 2\n"), 10, DuplicateKeyInherit)
		if err != nil {
			t.Fatalf("ParseYAMLDocuments() error = %v", err)
		}
		defer func() {
			for _, v := range values {
				ReleaseValue(v)
			}
		}()
		if len(values) != 2 || values[0].Map["a"] == nil || values[1].Map["b"] == nil {
			t.Fatalf("documents = %v, want two documents around the comment", values)
		}
	})

	t.Run("array value ended by document-end marker", func(t *testing.T) {
		values, err := ParseYAMLDocuments([]byte("a:\n  - 1\n  - 2\n...\nb: 2\n"), 10, DuplicateKeyInherit)
		if err != nil {
			t.Fatalf("ParseYAMLDocuments() error = %v", err)
		}
		defer func() {
			for _, v := range values {
				ReleaseValue(v)
			}
		}()
		if len(values) != 2 {
			t.Fatalf("document count = %d, want 2", len(values))
		}
		arr := values[0].Map["a"]
		if arr == nil || arr.Type != ValueTypeArray || len(arr.Array) != 2 {
			t.Errorf("a = %v, want the two-element array before '...'", arr)
		}
	})

	t.Run("trailing separators after last document", func(t *testing.T) {
		values, err := ParseYAMLDocuments([]byte("a: 1\n---\n...\n"), 10, DuplicateKeyInherit)
		if err != nil {
			t.Fatalf("ParseYAMLDocuments() error = %v", err)
		}
		defer func() {
			for _, v := range values {
				ReleaseValue(v)
			}
		}()
		if len(values) != 1 || values[0].Map["a"] == nil {
			t.Fatalf("documents = %v, want exactly one document before the trailing separators", values)
		}
	})
}

// TestParseBoundaryBranches drives the epilogue/trailing-content branches the
// shape tables miss: trailing comment lines after the root mapping, stray
// content after a document root (both single-document and multi-document
// entries), and the tokenizer-error path of ParseYAMLDocuments.
func TestParseBoundaryBranches(t *testing.T) {
	t.Run("trailing comment lines after the root", func(t *testing.T) {
		root, err := ParseYAML([]byte("a: 1\n# trailing comment\n"), 16)
		if err != nil {
			t.Fatalf("ParseYAML(trailing comment) error = %v", err)
		}
		if root == nil || root.Type != ValueTypeMap || len(root.Map) != 1 {
			t.Fatalf("root = %v, want a one-entry map", root)
		}
	})

	t.Run("stray content after a single-document root is rejected", func(t *testing.T) {
		_, err := ParseYAML([]byte("a: 1\nstray content\n"), 16)
		if err == nil {
			t.Fatal("ParseYAML(stray content) error = nil, want a loud rejection")
		}
	})

	t.Run("stray content after a document root in a stream is rejected", func(t *testing.T) {
		_, err := ParseYAMLDocuments([]byte("a: 1\nstray content\n"), 16, DuplicateKeyInherit)
		if err == nil {
			t.Fatal("ParseYAMLDocuments(stray content) error = nil, want a loud rejection")
		}
	})

	t.Run("stray content after a sequence root in a stream is rejected", func(t *testing.T) {
		// The sequence-root rejection fires before the stray line is
		// classified; the row pins that a stray line after a sequence can
		// never be silently swallowed either way.
		_, err := ParseYAMLDocuments([]byte("- 1\n- 2\nstray content\n"), 16, DuplicateKeyInherit)
		if err == nil {
			t.Fatal("ParseYAMLDocuments(sequence + stray) error = nil, want a loud rejection")
		}
	})

	t.Run("trailing comments between stream documents are skipped", func(t *testing.T) {
		docs, err := ParseYAMLDocuments([]byte("a: 1\n# tail of doc one\n---\nb: 2\n"), 16, DuplicateKeyInherit)
		if err != nil {
			t.Fatalf("ParseYAMLDocuments(comment between docs) error = %v", err)
		}
		if len(docs) != 2 {
			t.Fatalf("docs = %d, want 2 (comment lines must not split documents)", len(docs))
		}
	})

	t.Run("tokenizer error surfaces from ParseYAMLDocuments", func(t *testing.T) {
		_, err := ParseYAMLDocuments([]byte("a: 'unterminated\n"), 16, DuplicateKeyInherit)
		if err == nil {
			t.Fatal("ParseYAMLDocuments(unterminated quote) error = nil, want the lexer error")
		}
	})
}

// TestParseNestedValueBranches pins parseNestedValue's dispatch arms: EOF
// right after a key yields an empty scalar, an indent token opens the nested
// block, a comment block before content is skipped iteratively, and a nested
// plain scalar renders through the TokenValue arm.
func TestParseNestedValueBranches(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantPath string
		want     string
	}{
		{"EOF right after a key", "parent:", "PARENT", ""},
		{"nested block with comment first", "parent:\n  # note\n  child: 1\n", "PARENT_CHILD", "1"},
		{"nested plain scalar", "parent:\n  plain scalar\n", "PARENT", "plain scalar"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := ParseYAML([]byte(tt.input), 16)
			if err != nil {
				t.Fatalf("ParseYAML(%q) error = %v", tt.input, err)
			}
			flat, err := FlattenYAML(root, defaultFlattenCfg())
			if err != nil {
				t.Fatalf("FlattenYAML() error = %v", err)
			}
			if flat[tt.wantPath] != tt.want {
				t.Errorf("flat[%s] = %q, want %q (flat=%v)", tt.wantPath, flat[tt.wantPath], tt.want, flat)
			}
		})
	}
}

// ============================================================================
// Root-indented documents (per-document root-column adoption) and trailing
// comment key-scan tests
// ============================================================================

// flattenDoc flattens one parsed document for flat-key assertions.
func flattenDoc(t *testing.T, v *Value) map[string]string {
	t.Helper()
	flat, err := FlattenYAML(v, defaultFlattenCfg())
	if err != nil {
		t.Fatalf("FlattenYAML() error = %v", err)
	}
	return flat
}

// TestParseYAML_RootIndentedDocuments pins per-document root-column adoption:
// a uniformly indented document registers its own first content column as the
// stack base, so a nested block may dedent back to the document's root column
// (PyYAML and yaml.v3 accept all of these shapes). The base used to be
// hardcoded to 0 while dispatch consumed the first line's indentation, so
// every nested shape here failed the exact-match dedent rule.
func TestParseYAML_RootIndentedDocuments(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantFlat map[string]string
	}{
		{
			// c dedents back to the document's root column: a root-level
			// sibling of a, not nested inside it.
			name:     "root-indented nested map dedents to the root column",
			input:    "  a:\n    b: 2\n  c: 3\n",
			wantFlat: map[string]string{"A_B": "2", "C": "3"},
		},
		{
			name:     "root-indented nested sequence",
			input:    "  seq:\n    - x\n    - y\n  after: 1\n",
			wantFlat: map[string]string{"SEQ_0": "x", "SEQ_1": "y", "AFTER": "1"},
		},
		{
			name:     "deep root indent",
			input:    "    a:\n        b: 1\n    c: 2\n",
			wantFlat: map[string]string{"A_B": "1", "C": "2"},
		},
		{
			// Blank and comment lines precede the first structural token and
			// must not push levels or adopt a root column of their own.
			name:     "blank and comment preamble before the root",
			input:    "\n# lead\n  a:\n    b: 1\n  c: 2\n",
			wantFlat: map[string]string{"A_B": "1", "C": "2"},
		},
		{
			// No dedent before EOF: loads as before the fix.
			name:     "flat root-indented document",
			input:    "  a: 1\n  b: 2\n",
			wantFlat: map[string]string{"A": "1", "B": "2"},
		},
		{
			name:     "unindented document unchanged",
			input:    "a:\n  b: 2\nc: 3\n",
			wantFlat: map[string]string{"A_B": "2", "C": "3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, err := ParseYAML([]byte(tt.input), 10)
			if err != nil {
				t.Fatalf("ParseYAML(%q) error = %v", tt.input, err)
			}
			defer ReleaseValue(value)
			flat := flattenDoc(t, value)
			for k, want := range tt.wantFlat {
				if flat[k] != want {
					t.Errorf("flat[%q] = %q, want %q (flat: %v)", k, flat[k], want, flat)
				}
			}
		})
	}
}

// TestParseYAML_MixedRootColumnsRejected pins the strictness the adoption fix
// buys: once the root column is the document's real first content column, a
// key DEDENTING BELOW it matches no level and fails the exact-match rule —
// the same rejection PyYAML and yaml.v3 produce for inconsistent root
// indentation.
func TestParseYAML_MixedRootColumnsRejected(t *testing.T) {
	_, err := ParseYAML([]byte(" a: 1\nb: 2\n"), 10)
	if err == nil {
		t.Fatal("mixed root columns accepted; want a loud dedent rejection")
	}
	if !strings.Contains(err.Error(), "enclosing indentation level") {
		t.Errorf("error = %v, want the dedent guidance", err)
	}
}

// TestParseYAMLDocuments_RootIndentedDocuments pins that root-column adoption
// re-arms per document: a marker resets the stack, so each document's root
// column is its own — not the previous document's and not a hardcoded 0.
func TestParseYAMLDocuments_RootIndentedDocuments(t *testing.T) {
	t.Run("second document root-indented and nested", func(t *testing.T) {
		values, err := ParseYAMLDocuments([]byte("a: 1\n---\n  c:\n    d: 2\n  e: 3\n"), 10, DuplicateKeyInherit)
		if err != nil {
			t.Fatalf("ParseYAMLDocuments() error = %v", err)
		}
		defer func() {
			for _, v := range values {
				ReleaseValue(v)
			}
		}()
		if len(values) != 2 {
			t.Fatalf("document count = %d, want 2", len(values))
		}
		flat := flattenDoc(t, values[1])
		if flat["C_D"] != "2" || flat["E"] != "3" {
			t.Errorf("second document flat = %v, want C_D=2 E=3 (e is a root sibling of c)", flat)
		}
	})

	t.Run("both documents root-indented", func(t *testing.T) {
		values, err := ParseYAMLDocuments([]byte("  a: 1\n---\n  b: 2\n"), 10, DuplicateKeyInherit)
		if err != nil {
			t.Fatalf("ParseYAMLDocuments() error = %v", err)
		}
		defer func() {
			for _, v := range values {
				ReleaseValue(v)
			}
		}()
		if len(values) != 2 {
			t.Fatalf("document count = %d, want 2", len(values))
		}
		if flat := flattenDoc(t, values[0]); flat["A"] != "1" {
			t.Errorf("first document flat = %v, want A=1", flat)
		}
		if flat := flattenDoc(t, values[1]); flat["B"] != "2" {
			t.Errorf("second document flat = %v, want B=2", flat)
		}
	})

	t.Run("inline content after the marker adopts its own column", func(t *testing.T) {
		values, err := ParseYAMLDocuments([]byte("--- a: 1\n"), 10, DuplicateKeyInherit)
		if err != nil {
			t.Fatalf("ParseYAMLDocuments() error = %v", err)
		}
		defer func() {
			for _, v := range values {
				ReleaseValue(v)
			}
		}()
		if len(values) != 1 {
			t.Fatalf("document count = %d, want 1", len(values))
		}
		if flat := flattenDoc(t, values[0]); flat["A"] != "1" {
			t.Errorf("document flat = %v, want A=1", flat)
		}
	})
}

// TestParseYAML_TrailingCommentColonRejected pins the trailing-comment key
// scan: a ": " inside a trailing comment is not a key separator, so the line
// fails loudly as a separator-less scalar — the same class of rejection a
// plain comment-only line already produced — instead of silently storing an
// empty-value key and dropping the comment.
func TestParseYAML_TrailingCommentColonRejected(t *testing.T) {
	_, err := ParseYAML([]byte("a #b: c\nd: 2\n"), 10)
	if err == nil {
		t.Fatal("colon inside a trailing comment accepted; the comment content was silently dropped")
	}
	if !strings.Contains(err.Error(), "not part of a mapping entry") {
		t.Errorf("error = %v, want the mapping-entry guidance", err)
	}
	// A real separator before the comment keeps the line a key line.
	value, err := ParseYAML([]byte("k: v # c: d\n"), 10)
	if err != nil {
		t.Fatalf("ParseYAML(real separator before comment) error = %v", err)
	}
	defer ReleaseValue(value)
	if v := value.Map["k"]; v == nil || v.Scalar != "v" {
		t.Errorf("k = %v, want scalar \"v\" (comment after the value must not truncate it)", v)
	}
}
