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

// TestYAMLLexer_ColonSpaceInsideValue pins the flow-depth rule: a ':' (or
// comment '#') only ends a value at brace depth 0. Inside an inline
// JSON/flow region both are data, so values embedding JSON with ": "
// separators scan as one token instead of being misread as a key.
func TestYAMLLexer_ColonSpaceInsideValue(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantKey string
		wantVal string
	}{
		{
			name:    "cookie string embedding spaced JSON",
			input:   `apnews.com: Code=abc; g_state={"i_l": 0}`,
			wantKey: "apnews.com",
			wantVal: `Code=abc; g_state={"i_l": 0}`,
		},
		{
			name:    "value that is spaced JSON",
			input:   `g_state: {"i_l": 0, "i_e": {"x": 1}}`,
			wantKey: "g_state",
			wantVal: `{"i_l": 0, "i_e": {"x": 1}}`,
		},
		{
			name:    "colons and hash inside JSON strings are data",
			input:   `k: {"a": "b:c #d}", "e": [1, 2]}`,
			wantKey: "k",
			wantVal: `{"a": "b:c #d}", "e": [1, 2]}`,
		},
		{
			name:    "escaped quote inside JSON string keeps brace balance",
			input:   `k: {"a": "quote \" brace }"}`,
			wantKey: "k",
			wantVal: `{"a": "quote \" brace }"}`,
		},
		{
			name:    "bracket flow region with colon-space",
			input:   `k: arr=[{"i": 2}]; x=1`,
			wantKey: "k",
			wantVal: `arr=[{"i": 2}]; x=1`,
		},
		{
			name:    "comment after closed flow region still applies",
			input:   `k: {"a": 1} # note`,
			wantKey: "k",
			wantVal: `{"a": 1}`,
		},
		{
			name:    "unclosed flow region scans to end of line (lenient)",
			input:   `k: {"a": 1`,
			wantKey: "k",
			wantVal: `{"a": 1`,
		},
		{
			name:    "comment at depth 0 after plain value unchanged",
			input:   `k: v # c`,
			wantKey: "k",
			wantVal: `v`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens := iyTokenize(t, tt.input)

			var key, val *Token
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
				}
			}
			if key == nil || val == nil {
				t.Fatalf("expected a key and a value token, got %d tokens", len(tokens))
			}
			if key.Value != tt.wantKey {
				t.Errorf("key token = %q, want %q", key.Value, tt.wantKey)
			}
			if val.Value != tt.wantVal {
				t.Errorf("value token = %q, want %q", val.Value, tt.wantVal)
			}
			// The first value on the line must be the ONLY value token: a
			// ": " inside the value must not split it into extra tokens.
			valueCount := 0
			for _, tok := range tokens {
				if tok.Type == TokenValue {
					valueCount++
				}
			}
			if valueCount != 1 {
				t.Errorf("got %d value tokens, want 1 (value was split)", valueCount)
			}
		})
	}
}

// TestYAMLLexer_ColonSpaceAtDepthZeroStillSplitsKeys pins the unchanged
// counterpart of the flow-depth rule: at brace depth 0 a colon+space still
// terminates the scalar, preserving "outer: inner: value" inline maps.
// (The parser rejects that shape — a plain value may not contain ": " — but
// the lexer keeps producing the separator tokens; see
// TestYAMLParser_Structure.)
func TestYAMLLexer_ColonSpaceAtDepthZeroStillSplitsKeys(t *testing.T) {
	tokens := iyTokenize(t, `outer: inner: value`)

	var got []Token
	for _, tok := range tokens {
		if tok.Type == TokenKey || tok.Type == TokenValue {
			got = append(got, tok)
		}
	}
	want := []struct {
		typ   TokenType
		value string
	}{
		{TokenKey, "outer"},
		{TokenKey, "inner"},
		{TokenValue, "value"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d key/value tokens, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Type != w.typ || got[i].Value != w.value {
			t.Errorf("token %d = (%v, %q), want (%v, %q)", i, got[i].Type, got[i].Value, w.typ, w.value)
		}
	}
}

// TestYAMLLexer_GluedColonStaysInKey pins the key-separator scan: only a
// colon followed by whitespace (or end of input) opens the mapping value, and
// the scan continues past colons that are glued to data. Returning false at
// the first glued colon made "localhost:8080: Code=abc" a value line; its
// pieces then vanished in the parser's mapping loop.
func TestYAMLLexer_GluedColonStaysInKey(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantKey string
		wantVal string
	}{
		{"port in key", `localhost:8080: Code=abc`, "localhost:8080", "Code=abc"},
		{"time in key", `12:30:00: late`, "12:30:00", "late"},
		{"url value", `url: https://example.com:8443/x`, "url", "https://example.com:8443/x"},
		{"time value", `at: 12:30:45`, "at", "12:30:45"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens := iyTokenize(t, tt.input)
			var key, val *Token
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
		})
	}
}

func TestYAMLLexer_QuotedStrings(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantKey string
		wantVal string
	}{
		{
			name:    "double quoted value",
			input:   `key: "value with spaces"`,
			wantKey: "key",
			wantVal: "value with spaces",
		},
		{
			name:    "single quoted value",
			input:   `key: 'value with spaces'`,
			wantKey: "key",
			wantVal: "value with spaces",
		},
		{
			name:    "double quoted key",
			input:   `"quoted key": value`,
			wantKey: "quoted key",
			wantVal: "value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokens := iyTokenize(t, tt.input)
			if len(tokens) < 2 {
				t.Fatalf("expected at least 2 tokens, got %d", len(tokens))
			}

			if tokens[0].Type != TokenKey || tokens[0].Value != tt.wantKey {
				t.Errorf("key token = %q, want %q", tokens[0].Value, tt.wantKey)
			}

			if tokens[1].Type != TokenValue || tokens[1].Value != tt.wantVal {
				t.Errorf("value token = %q, want %q", tokens[1].Value, tt.wantVal)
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

func TestYAMLLexer_NextToken(t *testing.T) {
	lexer := newYAMLLexer([]byte("key: value"))

	// Test NextToken one at a time
	tok, err := lexer.NextToken()
	if err != nil {
		t.Fatalf("NextToken() error = %v", err)
	}
	if tok.Type != TokenKey {
		t.Errorf("first token type = %v, want TokenKey", tok.Type)
	}

	tok, err = lexer.NextToken()
	if err != nil {
		t.Fatalf("NextToken() error = %v", err)
	}
	if tok.Type != TokenValue {
		t.Errorf("second token type = %v, want TokenValue", tok.Type)
	}

	tok, err = lexer.NextToken()
	if err != nil {
		t.Fatalf("NextToken() error = %v", err)
	}
	if tok.Type != TokenEOF {
		t.Errorf("third token type = %v, want TokenEOF", tok.Type)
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

// TestYAMLLexer_DocumentEndBoundaries pins the isDocumentEnd guard rails:
// fewer than three trailing dots and a marker glued to following text both
// stay plain scalar data — only a whitespace-terminated "..." at a token
// start ends the document.
func TestYAMLLexer_DocumentEndBoundaries(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantValue string
	}{
		{"two trailing dots stay data", "a: b..\n", "b.."},
		{"marker glued to text stays data", "a: b...c\n", "b...c"},
		{"dots after non-space stay data", "a: b(c...d)\n", "b(c...d)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, err := ParseYAML([]byte(tt.input), 10)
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

// TestYAMLLexer_DocumentEndGuardRails pins isDocumentEnd's defensive
// branches through the parse path: dots that cannot form a marker (fewer
// than three left in the input, or a marker shape glued directly onto a
// preceding quoted token) never end the document — the first stays scalar
// data, the second makes the stray content a loud parse error instead of a
// silent truncation.
func TestYAMLLexer_DocumentEndGuardRails(t *testing.T) {
	t.Run("fewer than three dots are a loud stray-content error", func(t *testing.T) {
		// ".." at end of input (no trailing newline) is the exact boundary:
		// pos+2 == len inside isDocumentEnd, so the dots never read as a
		// marker; the stray root-level content then surfaces as the
		// documented hard error instead of silent truncation.
		_, err := ParseYAML([]byte("a: b\n.."), 10)
		if err == nil {
			t.Error("ParseYAML(\"a: b\\n..\") error = nil, want a loud parse error for the stray dots")
		}
	})

	t.Run("marker glued to a quoted value is a loud error", func(t *testing.T) {
		// 'b' closed, then "..." follows with no separating whitespace: the
		// marker guard rejects the document-end reading, and the stray dots
		// after the scalar surface as a parse error (never silent data loss).
		if _, err := ParseYAML([]byte("a: 'b'..."), 10); err == nil {
			t.Error("ParseYAML(\"a: 'b'...\") error = nil, want a loud parse error")
		}
	})
}
