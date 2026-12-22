package internal

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

// ============================================================================
// YAML Lexer Tests
// ============================================================================

// iyTokenize lexes input and fails the test on a lexer error.
func iyTokenize(t *testing.T, input string) []Token {
	t.Helper()
	lexer := newYAMLLexer([]byte(input))
	tokens, err := lexer.tokenizeInto(nil)
	if err != nil {
		t.Fatalf("tokenizeInto(%q) error = %v", input, err)
	}
	return tokens
}

// TestYAMLLexer_TokenSequences pins complete token streams for the basic
// single- and multi-line shapes: key/value order, document separators, dash
// handling, quoting, line/indent bookkeeping, and every supported line
// ending (LF, CRLF, bare CR).
//
// Matching semantics: each want entry is matched against the token at the
// same position (prefix match — the stream may be longer). A field left at
// its zero value in a want entry is not compared; a TokenEOF want entry
// must additionally be the final token of the stream.
func TestYAMLLexer_TokenSequences(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []struct {
			typ    TokenType
			val    string
			indent int
			line   int
		}
	}{
		{
			name:  "simple key and value",
			input: "key: value",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "key", 0, 1},
				{TokenValue, "value", 0, 1},
				{TokenEOF, "", 0, 1},
			},
		},
		{
			name:  "nested keys carry indent level",
			input: "database:\n  host: localhost",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "database", 0, 1},
				{TokenNewline, "", 0, 1},
				{TokenIndent, "", 1, 2},
				{TokenKey, "host", 1, 2},
				{TokenValue, "localhost", 1, 2},
			},
		},
		{
			name:  "document start then key",
			input: "---\nkey: value",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenDocumentStart, "", 0, 1},
				{TokenNewline, "", 0, 1},
				{TokenKey, "key", 0, 2},
				{TokenValue, "value", 0, 2},
				{TokenEOF, "", 0, 2},
			},
		},
		{
			// "---" exactly at EOF still scans as a document separator
			// (isDocumentStart treats end-of-input as a valid follower).
			name:  "document start at end of input",
			input: "---",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenDocumentStart, "", 0, 1},
				{TokenEOF, "", 0, 1},
			},
		},
		{
			// "---" followed by a non-space character is NOT a document
			// separator: the line classifies as a plain key whose value
			// happens to start with three dashes.
			name:  "triple dash followed by non-space stays a key",
			input: "---key: v",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "---key", 0, 1},
				{TokenValue, "v", 0, 1},
				{TokenEOF, "", 0, 1},
			},
		},
		{
			name:  "dash inside key",
			input: "api-key: value",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "api-key", 0, 1},
				{TokenValue, "value", 0, 1},
				{TokenEOF, "", 0, 1},
			},
		},
		{
			name:  "colon inside quoted value",
			input: `url: "https://example.com:8080"`,
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "url", 0, 1},
				{TokenValue, "https://example.com:8080", 0, 1},
				{TokenEOF, "", 0, 1},
			},
		},
		// Quoted keys and values extract with the quotes stripped.
		{
			name:  "double quoted value",
			input: `key: "value with spaces"`,
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "key", 0, 1},
				{TokenValue, "value with spaces", 0, 1},
				{TokenEOF, "", 0, 1},
			},
		},
		{
			name:  "single quoted value",
			input: `key: 'value with spaces'`,
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "key", 0, 1},
				{TokenValue, "value with spaces", 0, 1},
				{TokenEOF, "", 0, 1},
			},
		},
		{
			name:  "double quoted key",
			input: `"quoted key": value`,
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "quoted key", 0, 1},
				{TokenValue, "value", 0, 1},
				{TokenEOF, "", 0, 1},
			},
		},
		{
			name:  "line tracking across lines",
			input: "key1: value1\nkey2: value2",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "key1", 0, 1},
				{TokenValue, "value1", 0, 1},
				{TokenNewline, "", 0, 1},
				{TokenKey, "key2", 0, 2},
				{TokenValue, "value2", 0, 2},
				{TokenEOF, "", 0, 2},
			},
		},
		{
			name:  "empty input yields only EOF",
			input: "",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenEOF, "", 0, 1},
			},
		},
		{
			name:  "CRLF line endings",
			input: "key1: value1\r\nkey2: value2",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "key1", 0, 1},
				{TokenValue, "value1", 0, 1},
				{TokenNewline, "", 0, 1},
				{TokenKey, "key2", 0, 2},
				{TokenValue, "value2", 0, 2},
				{TokenEOF, "", 0, 2},
			},
		},
		{
			// Bare CR is a full line ending (handleNewline accepts CR,
			// CRLF and LF): the value stops before the CR and the next
			// key starts on line 2.
			name:  "bare CR line ending",
			input: "key: value\rnext: v",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "key", 0, 1},
				{TokenValue, "value", 0, 1},
				{TokenNewline, "", 0, 1},
				{TokenKey, "next", 0, 2},
				{TokenValue, "v", 0, 2},
				{TokenEOF, "", 0, 2},
			},
		},
		{
			// Tab(s) as SEPARATION after the key colon are legal YAML
			// whitespace; only line-leading tabs (indentation) reject.
			name:  "tab as separation after colon",
			input: "key:\tvalue",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "key", 0, 1},
				{TokenValue, "value", 0, 1},
				{TokenEOF, "", 0, 1},
			},
		},
		{
			// Non-ASCII keys and values pass through the scanners
			// byte-for-byte; case folding never applies at token level.
			name:  "unicode key and value preserved",
			input: "键: 值",
			want: []struct {
				typ    TokenType
				val    string
				indent int
				line   int
			}{
				{TokenKey, "键", 0, 1},
				{TokenValue, "值", 0, 1},
				{TokenEOF, "", 0, 1},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens := iyTokenize(t, tt.input)
			if len(tokens) < len(tt.want) {
				t.Fatalf("got %d tokens, want at least %d", len(tokens), len(tt.want))
			}
			for i, w := range tt.want {
				got := tokens[i]
				if got.Type != w.typ {
					t.Errorf("token[%d].Type = %v, want %v", i, got.Type, w.typ)
					continue
				}
				if w.val != "" && got.Value != w.val {
					t.Errorf("token[%d].Value = %q, want %q", i, got.Value, w.val)
				}
				if w.line != 0 && got.Line != w.line {
					t.Errorf("token[%d].Line = %d, want %d", i, got.Line, w.line)
				}
				if w.indent != 0 && got.Indent != w.indent {
					t.Errorf("token[%d].Indent = %d, want %d", i, got.Indent, w.indent)
				}
				if w.typ == TokenEOF && i != len(tokens)-1 {
					t.Errorf("token[%d] is EOF but %d tokens follow", i, len(tokens)-1-i)
				}
			}
		})
	}
}

// TestYAMLLexer_TokenCounts pins the exact per-type token counts for the
// canonical multi-line shapes (indent/dedent balance included).
func TestYAMLLexer_TokenCounts(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  map[TokenType]int
	}{
		{
			name:  "nested keys",
			input: "database:\n  host: localhost\n  port: 5432",
			want: map[TokenType]int{
				TokenKey:     3,
				TokenValue:   2,
				TokenNewline: 2,
				TokenIndent:  1,
				TokenDedent:  1,
				TokenEOF:     1,
			},
		},
		{
			name:  "array items",
			input: "items:\n  - one\n  - two\n  - three",
			want: map[TokenType]int{
				TokenKey:     1,
				TokenValue:   3,
				TokenDash:    3,
				TokenNewline: 3,
				TokenIndent:  1,
				TokenDedent:  1,
				TokenEOF:     1,
			},
		},
		{
			name:  "comments",
			input: "# This is a comment\nkey: value # inline comment",
			want: map[TokenType]int{
				TokenComment: 2,
				TokenKey:     1,
				TokenValue:   1,
				TokenNewline: 1,
				TokenEOF:     1,
			},
		},
		{
			name:  "multiple documents",
			input: "---\ndoc1: value\n---\ndoc2: value2",
			want: map[TokenType]int{
				TokenDocumentStart: 2,
				TokenKey:           2,
				TokenValue:         2,
				TokenNewline:       3,
				TokenEOF:           1,
			},
		},
		{
			// Exact balance, verified against handleNewline: level 1 and
			// level 2 pushes emit 2 Indent tokens; the mid-document dedent
			// to level 1 and the EOF cleanup together emit 2 Dedent tokens.
			name:  "indent and dedent balance",
			input: "root:\n  nested:\n    deep: value\n  back: here",
			want: map[TokenType]int{
				TokenKey:     4,
				TokenValue:   2,
				TokenNewline: 3,
				TokenIndent:  2,
				TokenDedent:  2,
				TokenEOF:     1,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens := iyTokenize(t, tt.input)
			got := make(map[TokenType]int)
			for _, tok := range tokens {
				got[tok.Type]++
			}
			if len(got) != len(tt.want) {
				t.Fatalf("token type counts = %v, want exactly %v", got, tt.want)
			}
			for typ, n := range tt.want {
				if got[typ] != n {
					t.Errorf("token type %v: got %d, want %d (all counts: %v)", typ, got[typ], n, got)
				}
			}
		})
	}
}

// TestYAMLLexer_IndentDepthCap pins the DoS guard in handleNewline: the
// indent stack holds at most maxIndentDepth (256) entries, so a document of
// successively deeper lines is rejected with a YAMLError once the 256th
// indent increase would be pushed. 255 increases (stack depth 256 including
// the root level) still tokenize cleanly.
func TestYAMLLexer_IndentDepthCap(t *testing.T) {
	build := func(levels int) string {
		var b strings.Builder
		b.WriteString("k0: v")
		for i := 1; i <= levels; i++ {
			b.WriteByte('\n')
			b.WriteString(strings.Repeat(" ", 2*i))
			b.WriteString("k" + strconv.Itoa(i) + ": v")
		}
		return b.String()
	}

	t.Run("255 deeper lines still tokenize", func(t *testing.T) {
		tokens := iyTokenize(t, build(255))
		indents := 0
		for _, tok := range tokens {
			if tok.Type == TokenIndent {
				indents++
			}
		}
		if indents != 255 {
			t.Errorf("indent tokens = %d, want 255", indents)
		}
	})

	t.Run("256th deeper line hits the cap", func(t *testing.T) {
		lexer := newYAMLLexer([]byte(build(300)))
		_, err := lexer.tokenizeInto(nil)
		if err == nil {
			t.Fatal("tokenizeInto(deeply indented) error = nil, want indent-depth error")
		}
		if !strings.Contains(err.Error(), "maximum indent depth exceeded") {
			t.Errorf("error = %v, want it to mention the indent depth cap", err)
		}
	})
}

// TestYAMLLexer_TabIndentationRejected pins that tabs used as indentation
// error (YAML allows tabs only as separation between tokens): on
// continuation lines, on the first line of input, and in front of a comment.
// Whitespace-only lines tolerate tabs, separation tabs after a token stay
// legal, and tabs inside block-scalar content are preserved verbatim.
func TestYAMLLexer_TabIndentationRejected(t *testing.T) {
	for name, doc := range map[string]string{
		"continuation line":   "root:\n\t\tnested: value",
		"first line":          "\tkey: value",
		"mixed space+tab":     "root:\n  \tnested: value",
		"in front of comment": "a: 1\n\t# note\nb: 2",
	} {
		lexer := newYAMLLexer([]byte(doc))
		if _, err := lexer.tokenizeInto(nil); err == nil {
			t.Errorf("%s: tokenizeInto(%q) = nil error, want tab-indentation rejection", name, doc)
		} else if !strings.Contains(err.Error(), "tab character in indentation") {
			t.Errorf("%s: error = %v, want the tab-indentation message", name, err)
		}
	}

	// Tolerated shapes must keep tokenizing: tab-only blank lines between
	// entries, separation tabs after the key colon and after a dash, and a
	// trailing whitespace-only line at EOF.
	for name, doc := range map[string]string{
		"tab-only blank line":        "a: 1\n\t\nb: 2\n",
		"separation tab after colon": "key:\tvalue\n",
		"separation tab after dash":  "list:\n  -\titem\n",
		"trailing tabs at EOF":       "a: 1\n\t",
	} {
		lexer := newYAMLLexer([]byte(doc))
		if _, err := lexer.tokenizeInto(nil); err != nil {
			t.Errorf("%s: tokenizeInto(%q) error = %v, want success", name, doc, err)
		}
	}
}

// TestYAMLLexer_TabInBlockScalarContentPreserved pins that tabs inside a
// block scalar's body (beyond its detected indentation) are content, not
// indentation: the structural tab rejection must not reach them.
func TestYAMLLexer_TabInBlockScalarContentPreserved(t *testing.T) {
	value, err := ParseYAML([]byte("a: |\n  x\ty\n  \tz\n"), 10)
	if err != nil {
		t.Fatalf("ParseYAML() error = %v", err)
	}
	sv := value.Map["a"]
	if sv == nil || sv.Scalar != "x\ty\n\tz\n" {
		t.Errorf("a = %v, want preserved tab content", sv)
	}
}

// TestYAMLLexer_ColonSemantics merges the three colon rules into one table.
//
//   - glued-in-key: only a colon followed by whitespace (or end of input)
//     opens the mapping value; the key-separator scan continues past colons
//     glued to data (returning false at the first glued colon once made
//     "localhost:8080: Code=abc" a value line whose pieces then vanished).
//   - flow-depth-data: a ':' (or '#') only ends a value at brace depth 0, so
//     values embedding JSON with ": " separators scan as ONE value token
//     (wantOneValue pins the not-split invariant).
//   - depth-0-splits: at depth 0 a colon+space still terminates the scalar,
//     preserving "outer: inner: value" separator tokens (the parser rejects
//     that shape — a plain value may not contain ": " — but the lexer must
//     keep producing them).
func TestYAMLLexer_ColonSemantics(t *testing.T) {
	type kv struct {
		typ TokenType
		val string
	}
	tests := []struct {
		name         string
		input        string
		wantKey      string
		wantVal      string
		wantOneValue bool // assert the line yields exactly one value token
		wantSeq      []kv // non-nil: assert the exact ordered key/value token list
	}{
		// --- rule: glued-in-key ---
		{"glued port stays in key", `localhost:8080: Code=abc`, "localhost:8080", "Code=abc", false, nil},
		{"glued time stays in key", `12:30:00: late`, "12:30:00", "late", false, nil},
		{"glued colon in plain value", `url: https://example.com:8443/x`, "url", "https://example.com:8443/x", false, nil},
		{"glued colons in time value", `at: 12:30:45`, "at", "12:30:45", false, nil},

		// --- rule: flow-depth-data ---
		{"cookie string embedding spaced JSON", `apnews.com: Code=abc; g_state={"i_l": 0}`, "apnews.com", `Code=abc; g_state={"i_l": 0}`, true, nil},
		{"value that is spaced JSON", `g_state: {"i_l": 0, "i_e": {"x": 1}}`, "g_state", `{"i_l": 0, "i_e": {"x": 1}}`, true, nil},
		{"colons and hash inside JSON strings are data", `k: {"a": "b:c #d}", "e": [1, 2]}`, "k", `{"a": "b:c #d}", "e": [1, 2]}`, true, nil},
		{"escaped quote inside JSON string keeps brace balance", `k: {"a": "quote \" brace }"}`, "k", `{"a": "quote \" brace }"}`, true, nil},
		{"bracket flow region with colon-space", `k: arr=[{"i": 2}]; x=1`, "k", `arr=[{"i": 2}]; x=1`, true, nil},
		{"comment after closed flow region still applies", `k: {"a": 1} # note`, "k", `{"a": 1}`, true, nil},
		{"unclosed flow region scans to end of line (lenient)", `k: {"a": 1`, "k", `{"a": 1`, true, nil},
		{"comment at depth 0 after plain value unchanged", `k: v # c`, "k", `v`, false, nil},

		// --- rule: depth-0-splits ---
		{"depth-zero colon-space splits keys", `outer: inner: value`, "", "", false,
			[]kv{{TokenKey, "outer"}, {TokenKey, "inner"}, {TokenValue, "value"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens := iyTokenize(t, tt.input)

			if tt.wantSeq != nil {
				var got []kv
				for _, tok := range tokens {
					if tok.Type == TokenKey || tok.Type == TokenValue {
						got = append(got, kv{tok.Type, tok.Value})
					}
				}
				if len(got) != len(tt.wantSeq) {
					t.Fatalf("got %d key/value tokens, want %d (%v)", len(got), len(tt.wantSeq), got)
				}
				for i, w := range tt.wantSeq {
					if got[i] != w {
						t.Errorf("token %d = (%v, %q), want (%v, %q)", i, got[i].typ, got[i].val, w.typ, w.val)
					}
				}
				return
			}

			var key, val *Token
			valueCount := 0
			for i := range tokens {
				switch tokens[i].Type {
				case TokenKey:
					if key == nil {
						key = &tokens[i]
					}
				case TokenValue:
					if val == nil {
						val = &tokens[i]
					}
					valueCount++
				}
			}
			if key == nil || val == nil {
				t.Fatalf("expected a key and a value token, got %d tokens", len(tokens))
			}
			if key.Value != tt.wantKey {
				t.Errorf("key = %q, want %q", key.Value, tt.wantKey)
			}
			if val.Value != tt.wantVal {
				t.Errorf("value = %q, want %q", val.Value, tt.wantVal)
			}
			if tt.wantOneValue && valueCount != 1 {
				t.Errorf("got %d value tokens, want 1 (value was split)", valueCount)
			}
		})
	}
}

func TestYAMLLexer_EscapeSequences(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"newline", `"value\nline2"`, "value\nline2"},
		{"tab", `"value\ttab"`, "value\ttab"},
		{"carriage return", `"value\rreturn"`, "value\rreturn"},
		{"backslash", `"path\\to\\file"`, "path\\to\\file"},
		{"escaped quote", `"say \"hello\""`, `say "hello"`},
		// YAML single-quoted scalars are literal: a backslash survives
		// verbatim and only a doubled quote folds. The historical
		// escape-processing form ('\'' → ') was a YAML spec violation that
		// corrupted Windows paths.
		{"single-quoted backslash is literal", `'C:\Users\app'`, `C:\Users\app`},
		{"single-quoted trailing backslash", `'C:\Users\'`, `C:\Users\`},
		{"single-quoted doubled quote folds", `'it''s'`, `it's`},
		{
			// Unknown escapes hit scanQuotedString's default branch, which
			// keeps the backslash and the escaped character verbatim: "\x"
			// renders as "\x" (matching the .env double-quoted parser, whose
			// escapeTable falls back to the same "keep the backslash" rule).
			// Dropping the backslash corrupted Windows paths ("C:\Users\x"
			// became "C:Usersx").
			"unknown escape keeps the backslash",
			`"a\xz"`,
			`a\xz`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens := iyTokenize(t, "key: "+tt.input)

			// Find the value token
			for _, tok := range tokens {
				if tok.Type == TokenValue {
					if tok.Value != tt.expected {
						t.Errorf("value = %q, want %q", tok.Value, tt.expected)
					}
					return
				}
			}
			t.Error("no value token found")
		})
	}
}

// TestYAMLLexer_ErrorInputs collects the lexer's quoted-string error
// contracts in one table: a missing closing quote, a trailing backslash
// (escape at end of input — a different branch from the missing quote, which
// the former escape-at-EOF test never actually reached: its `\"` consumed
// the quote and errored as unterminated instead), a raw newline inside the
// quotes, and the null-byte escape (SECURITY: \0 is rejected at lexer level
// for defense in depth — null bytes enable log truncation, string truncation
// in C interop, and bypass of controls that expect no nulls).
func TestYAMLLexer_ErrorInputs(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantMsg string
	}{
		{"unterminated string", `key: "unterminated`, "unterminated"},
		{"escape sequence at end of input", `key: "value\`, "escape sequence"},
		{"newline inside quoted string", "key: \"abc\nnext: v", "unterminated"},
		{"null byte escape rejected", `key: "value\0null"`, "null byte"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lexer := newYAMLLexer([]byte(tt.input))
			_, err := lexer.tokenizeInto(nil)
			if err == nil {
				t.Fatalf("tokenize(%q) error = nil, want %q", tt.input, tt.wantMsg)
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("tokenize(%q) error = %q, want it to mention %q", tt.input, err, tt.wantMsg)
			}
		})
	}
}

// TestScanQuoted_EscapedLineBreakRejected pins the M4 fix: a backslash
// directly followed by a newline previously fell into the unknown-escape
// fallback, writing the raw backslash + newline into the value AND
// permanently skewing every later token's line number. It must error like
// the bare-newline guard does — loud, not silent. The input is built from
// explicit bytes so the backslash/LF adjacency cannot be confused with the
// legal two-character "\n" escape by source-level escaping.
func TestScanQuoted_EscapedLineBreakRejected(t *testing.T) {
	input := []byte{'m', 's', 'g', ':', ' ', '"',
		'h', 'e', 'l', 'l', 'o', ' ', 92, 10,
		' ', ' ', 'w', 'o', 'r', 'l', 'd', '"', '\n',
		'n', 'e', 'x', 't', ':', ' ', '1', '\n',
	}
	_, err := ParseYAML(input, 10)
	if err == nil {
		t.Fatal("ParseYAML error = nil, want an unterminated-string error for an escaped line break inside a quoted scalar")
	}
	var ye *YAMLError
	if !errors.As(err, &ye) {
		t.Fatalf("error = %v, want *YAMLError", err)
	}
	if !strings.Contains(ye.Message, "unterminated string") {
		t.Errorf("message = %q, want an unterminated-string diagnosis", ye.Message)
	}
}

// TestYAMLLexer_DocumentEndRules pins isDocumentEnd's guard rails through
// the parse path: only a whitespace-terminated "..." at a token start ends
// a document. Near-misses stay scalar data; shapes that cannot form a
// marker surface as a loud parse error instead of silent truncation.
func TestYAMLLexer_DocumentEndRules(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantErr   bool
		wantValue string
	}{
		{"two trailing dots stay data", "a: b..\n", false, "b.."},
		{"marker glued to text stays data", "a: b...c\n", false, "b...c"},
		{"dots after non-space stay data", "a: b(c...d)\n", false, "b(c...d)"},
		// ".." at end of input (pos+2 == len inside isDocumentEnd) never
		// reads as a marker; the stray root-level content then surfaces as
		// the documented hard error.
		{"stray dots at EOF are a loud error", "a: b\n..", true, ""},
		// 'b' closed, then "..." with no separating whitespace: the stray
		// dots after the scalar error loudly (never silent data loss).
		{"marker glued to a quoted value is a loud error", "a: 'b'...", true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, err := ParseYAML([]byte(tt.input), 10)
			if tt.wantErr {
				if err == nil {
					if value != nil {
						ReleaseValue(value)
					}
					t.Errorf("ParseYAML(%q) error = nil, want a loud parse error", tt.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseYAML(%q) error = %v, want the dots kept as data", tt.input, err)
			}
			defer ReleaseValue(value)
			if got := value.Map["a"].Scalar; got != tt.wantValue {
				t.Errorf("a = %q, want %q", got, tt.wantValue)
			}
		})
	}
}

// TestLexerScanKeyStartFallback pins the direct-scan fallback's branch
// contract (reached in production only from quoted-span dispatch positions):
// colon-at-end-of-input is a key separator, CR ends the scan, and a JSON
// string inside a flow region is skipped without corrupting depth tracking.
func TestLexerScanKeyStartFallback(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		pos        int
		wantIsKey  bool
		wantOffset int // colon offset when wantIsKey; -1 otherwise
	}{
		{"colon at end of input is a separator", "KEY:", 0, true, 3},
		{"CR before any separator ends the scan", "ABC\rX: 1", 0, false, -1},
		{"JSON string inside flow region is skipped", `{"a": 1}`, 0, false, -1},
		{"flow-internal colon is data; trailing separator qualifies", `{a: 1}: tail`, 0, true, 6},
		{"glued colons skipped; first spaced colon qualifies", "localhost:8080: log", 0, true, 14},
		{"qualified separator with space", "KEY: 1", 0, true, 3},
		{"qualified separator with tab", "KEY\t: 1", 0, true, 4},
		{"unterminated quote falls through byte-wise", `it's: 1`, 0, true, 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := newYAMLLexer([]byte(tt.input))
			l.pos = tt.pos
			gotKey, gotOffset := l.scanKeyStart()
			if gotKey != tt.wantIsKey || gotOffset != tt.wantOffset {
				t.Errorf("scanKeyStart(%q from %d) = (%v, %d), want (%v, %d)",
					tt.input, tt.pos, gotKey, gotOffset, tt.wantIsKey, tt.wantOffset)
			}
		})
	}
}

// TestTokenSlicePoolGuards pins the token-slice pool's defensive branches:
// a poisoned pool yields a fresh slice, nil/nil-wrapped puts are no-ops, and
// oversized slices are dropped instead of pooled.
func TestTokenSlicePoolGuards(t *testing.T) {
	t.Run("poisoned pool yields a fresh slice", func(t *testing.T) {
		for i := 0; i < 4; i++ {
			tokenSlicePool.Put(new(int))
		}
		p := getTokenSlice()
		if p == nil || *p == nil {
			t.Fatal("getTokenSlice() returned nil for a poisoned pool")
		}
		if len(*p) != 0 {
			t.Errorf("fresh slice len = %d, want 0", len(*p))
		}
	})

	t.Run("nil and nil-wrapped puts are no-ops", func(t *testing.T) {
		putTokenSlice(nil)
		var nilSlice []Token
		putTokenSlice(&nilSlice)
	})

	t.Run("oversized slices are not pooled", func(t *testing.T) {
		big := make([]Token, 0, MaxPooledYAMLTokenCount+1)
		putTokenSlice(&big) // must not panic and must not enter the pool
	})
}

// TestLexerReleaseDropsOversizedSlices pins release's hygiene branches: each
// oversized slice (tokens, key-scan colons/spans) is dropped rather than
// pooled; small slices are cleared and truncated.
func TestLexerReleaseDropsOversizedSlices(t *testing.T) {
	l := newYAMLLexer([]byte("a: 1\n"))
	l.tokens = make([]Token, 0, maxPooledLexerTokens+1)
	l.keyScanColons = make([]int, 0, maxPooledLexerTokens+1)
	l.keyScanSpans = make([]keyScanSpan, 0, maxPooledLexerTokens+1)
	l.release()
	if l.tokens != nil || l.keyScanColons != nil || l.keyScanSpans != nil {
		t.Errorf("release() kept oversized slices: tokens=%d colons=%d spans=%d",
			cap(l.tokens), cap(l.keyScanColons), cap(l.keyScanSpans))
	}
}

// TestIsCommentStartBoundaries pins the whitespace-preceded '#' rule directly,
// including the pos==0 (beginning of input) and after-newline cases.
func TestIsCommentStartBoundaries(t *testing.T) {
	tests := []struct {
		input string
		pos   int
		want  bool
	}{
		{"#c", 0, true},    // pos 0 counts as a comment start
		{"a #b", 2, true},  // space-preceded
		{"a\t#b", 2, true}, // tab-preceded
		{"a\n#b", 2, true}, // newline-preceded
		{"a\r#b", 2, true}, // CR-preceded
		{"a#b", 1, false},  // mid-token '#' is plain data
		{"a:#b", 2, false}, // glued '#' is plain data
	}
	for _, tt := range tests {
		if got := isCommentStart([]byte(tt.input), tt.pos); got != tt.want {
			t.Errorf("isCommentStart(%q, %d) = %v, want %v", tt.input, tt.pos, got, tt.want)
		}
	}
}

// TestLexerTabIndentWithContentRejects pins the tab-indent violation with
// content on the tabbed line (the tab-only variant is covered by
// TestYAMLLexer_TabIndentationRejected).
func TestLexerTabIndentWithContentRejects(t *testing.T) {
	lexer := newYAMLLexer([]byte("a: 1\n\tb: 2\n"))
	_, err := lexer.tokenizeInto(nil)
	if err == nil {
		t.Fatal("tokenizeInto(tab-indented content) error = nil, want the tab-indent violation")
	}
}

// TestLexerDocumentEndAtExactEOF pins the '...' marker with nothing after
// it: the guard must treat end-of-input as a valid terminator.
func TestLexerDocumentEndAtExactEOF(t *testing.T) {
	tokens := iyTokenize(t, "a: 1\n...")
	found := false
	for _, tok := range tokens {
		if tok.Type == TokenDocumentEnd {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("no TokenDocumentEnd in %v (tokens: %v)", tokens, tokens)
	}
}

// TestScanUnicodeEscapeOutOfRange pins the \U escape guard: a value beyond
// Unicode range stays verbatim instead of rendering an invalid rune.
func TestScanUnicodeEscapeOutOfRange(t *testing.T) {
	tokens := iyTokenize(t, "K: \"x\\U00110000\"\n")
	for _, tok := range tokens {
		if strings.Contains(tok.Value, "\\U00110000") {
			return // verbatim fallback observed
		}
	}
	t.Errorf("out-of-range \\U escape not preserved verbatim in %v", tokens)
}

// TestYAMLLexer_TrailingCommentColonNotKeySeparator pins the trailing-comment
// rule in both key-start scanners (buildKeyScanIndex and scanKeyStart share
// the state machine): a ": " inside a trailing comment is not a key
// separator. Without the rule, "a #b: c" indexed the comment's colon, scanKey
// truncated the key at the '#', and the line silently degraded to an
// empty-value key with the comment dropped.
func TestYAMLLexer_TrailingCommentColonNotKeySeparator(t *testing.T) {
	t.Run("colon inside comment yields a value line, not a key", func(t *testing.T) {
		tokens := iyTokenize(t, "a #b: c\nd: 2\n")
		for _, tok := range tokens {
			if tok.Type == TokenKey && tok.Value == "a" {
				t.Errorf("comment colon produced a Key token for %q: %v", tok.Value, tokens)
			}
		}
		var sawValueA, sawComment, sawKeyD bool
		for _, tok := range tokens {
			switch {
			case tok.Type == TokenValue && tok.Value == "a":
				sawValueA = true
			case tok.Type == TokenComment && strings.Contains(tok.Value, "b: c"):
				sawComment = true
			case tok.Type == TokenKey && tok.Value == "d":
				sawKeyD = true
			}
		}
		if !sawValueA || !sawComment || !sawKeyD {
			t.Errorf("tokens = %v, want Value(a), Comment(b: c), Key(d)", tokens)
		}
	})

	t.Run("real separator before the comment stays a key line", func(t *testing.T) {
		tokens := iyTokenize(t, "k: v # c: d\n")
		if len(tokens) == 0 || tokens[0].Type != TokenKey || tokens[0].Value != "k" {
			t.Errorf("first token = %v, want Key(k)", tokens)
		}
	})

	t.Run("mid-token hash is still plain data", func(t *testing.T) {
		// '#' glued to the key text is not a comment start; the colon after
		// it remains the separator and key validation rejects the '#'.
		tokens := iyTokenize(t, "a#b: c\n")
		if len(tokens) == 0 || tokens[0].Type != TokenKey || tokens[0].Value != "a#b" {
			t.Errorf("first token = %v, want Key(a#b)", tokens)
		}
	})
}
