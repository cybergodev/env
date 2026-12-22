// Provides YAML lexing utilities.

package internal

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
)

// lexerBufferPool provides a pool of reusable bytes.Buffer instances.
// This reduces allocations for frequent buffer operations in the YAML lexer.
var lexerBufferPool = sync.Pool{
	New: func() any {
		return new(bytes.Buffer)
	},
}

// getLexerBuffer retrieves a bytes.Buffer from the pool.
// The buffer is reset before use.
func getLexerBuffer() *bytes.Buffer {
	buf, ok := lexerBufferPool.Get().(*bytes.Buffer)
	if !ok {
		// Fallback: create new buffer if pool returns unexpected type
		return new(bytes.Buffer)
	}
	buf.Reset()
	return buf
}

// putLexerBuffer returns a bytes.Buffer to the pool.
// Buffers with capacity exceeding MaxPooledByteSliceSize are discarded
// to prevent memory bloat.
func putLexerBuffer(buf *bytes.Buffer) {
	if buf == nil {
		return
	}
	// SECURITY: scrub the full backing array before pooling — Reset only
	// resets the length, so scanned (possibly secret-bearing) content would
	// otherwise survive in the pooled array across pool cycles. The lexer
	// uses the buffer as write-only scratch (Reset on Get), so Bytes()
	// starts at offset 0 and [:cap] spans the whole array. Sibling pools
	// (putTokenSlice, putReaderBuffer) apply the same discipline.
	if b := buf.Bytes(); b != nil {
		clear(b[:cap(b)])
	}
	if buf.Cap() <= MaxPooledByteSliceSize {
		lexerBufferPool.Put(buf)
	}
}

// TokenType represents the type of a YAML token.
type TokenType int

const (
	// TokenEOF marks the end of input.
	TokenEOF TokenType = iota
	// TokenNewline represents a newline character.
	TokenNewline
	// TokenDocumentStart represents a document separator (---).
	TokenDocumentStart
	// TokenKey represents a key in a key-value pair.
	TokenKey
	// TokenValue represents a scalar value.
	TokenValue
	// TokenDash represents the start of an array item.
	TokenDash
	// TokenColon represents the colon separator. It is never emitted by the
	// Lexer (scanKey consumes the colon inline); the constant is kept as a
	// synthetic "unknown token" fixture for parser tests.
	TokenColon
	// TokenComment represents a comment.
	TokenComment
	// TokenIndent represents increased indentation.
	TokenIndent
	// TokenDedent represents decreased indentation. Indent carries the
	// indentation level being dedented TO (the target level), consistently
	// between the buffered and EOF emit paths.
	TokenDedent
	// TokenDocumentEnd represents a document end marker (...). Appended
	// after TokenDedent so the existing iota positions (pinned implicitly by
	// symbol-based tests) stay stable.
	TokenDocumentEnd
)

// Token represents a YAML token.
type Token struct {
	Type     TokenType
	Value    string
	Line     int
	Column   int
	Indent   int // Nesting depth (0-based stack position of the line's column)
	IsQuoted bool
}

// lexerPool pools Lexer structs to avoid per-parse allocation.
var lexerPool = sync.Pool{
	New: func() any {
		return &Lexer{
			indents: make([]int, 1, 8),
		}
	},
}

// Lexer tokenizes YAML input.
type Lexer struct {
	input     []byte
	pos       int
	line      int
	column    int
	indent    int     // Current indentation level
	indents   []int   // Stack of indentation levels
	tokens    []Token // Buffered tokens
	tokenHead int     // Consumption index into tokens (see NextToken)
	buffered  bool    // Whether we have buffered tokens
	eof       bool    // Whether we've reached EOF
	// rootPending arms per-document root-column adoption: the first
	// structural token of a document fixes that document's root column as
	// the stack base (indents[0]), so a uniformly indented document dedents
	// back to its own first column instead of failing the exact-match rule
	// against a hardcoded base of 0. Blank and comment lines never adopt.
	rootPending bool
	// isKeyStart per-line index (see isKeyStart for the soundness argument).
	// keyScanLine is the line the index was built for (-1 = none);
	// keyScanColons holds the absolute offsets of every bare `": "` separator
	// on that line, sorted; keyScanSpans holds the quoted spans the scan
	// skips (including in-flow JSON strings), sorted by start. keyScanColon /
	// keyScanSpanIdx are moving read cursors into those slices. Slices reset
	// per line and are dropped at release when oversized (pool hygiene).
	keyScanLine    int
	keyScanColons  []int
	keyScanSpans   []keyScanSpan
	keyScanColon   int // moving read index into keyScanColons
	keyScanSpanIdx int // moving read index into keyScanSpans
}

// keyScanSpan is one quoted region isKeyStart's scan skips over, as absolute
// input offsets [start, end] with end pointing at the closing quote.
type keyScanSpan struct {
	start int
	end   int
}

// newYAMLLexer creates a lexer over a byte slice without copying it.
// This is the hot-path entry used by ParseYAML: the input aliases the
// caller's read buffer, which stays valid for the duration of Tokenize
// because every token value is copied out as an independent string
// (see trimInputRange and scanQuotedString).
func newYAMLLexer(input []byte) *Lexer {
	l, ok := lexerPool.Get().(*Lexer)
	if !ok {
		l = &Lexer{
			indents: make([]int, 1, 8),
		}
	}
	l.input = input
	l.pos = 0
	l.line = 1
	l.column = 1
	l.resetDocumentRoot()
	l.tokens = l.tokens[:0]
	l.tokenHead = 0
	l.buffered = false
	l.eof = false
	l.keyScanLine = -1
	l.keyScanColons = l.keyScanColons[:0]
	l.keyScanSpans = l.keyScanSpans[:0]
	l.keyScanColon = 0
	return l
}

// resetDocumentRoot re-arms root-column adoption: the stack returns to a
// single unseeded base and the next structural token re-fixes the root.
// Called when a document begins (lexer reset, a '---'/'...' marker) so each
// document carries its own root column, never the previous document's.
func (l *Lexer) resetDocumentRoot() {
	l.indents = l.indents[:1]
	l.indents[0] = 0
	l.indent = 0
	l.rootPending = true
}

// maxPooledLexerTokens bounds the retained buffered-token slice. The queue
// holds at most the pending indent/dedent tokens for one line, so this only
// guards against pathological growth.
const maxPooledLexerTokens = 64

// release returns the Lexer to the pool.
//
// The buffered-token slice is retained (cleared) rather than dropped: it
// starts at nil on every parse otherwise, and its append growth from 1 was
// ~11% of YAML parse allocations — indent/dedent buffering on nested
// documents re-walked the 1→2→4→… grow chain on every single parse.
//
// SECURITY: the full backing array is cleared, not just the live prefix —
// NextToken advances the slice head (l.tokens = l.tokens[1:]), so stale
// Token values before the offset still reference token strings (file
// content) and must be dropped before pooling.
func (l *Lexer) release() {
	l.input = nil
	if cap(l.tokens) > maxPooledLexerTokens {
		l.tokens = nil
	} else {
		clear(l.tokens[:cap(l.tokens)])
		l.tokens = l.tokens[:0]
	}
	// The key-scan index scales with the line that produced it; keep only
	// reasonably sized slices pooled (same hygiene as the token slice).
	if cap(l.keyScanColons) > maxPooledLexerTokens {
		l.keyScanColons = nil
	} else {
		l.keyScanColons = l.keyScanColons[:0]
	}
	if cap(l.keyScanSpans) > maxPooledLexerTokens {
		l.keyScanSpans = nil
	} else {
		clear(l.keyScanSpans[:cap(l.keyScanSpans)])
		l.keyScanSpans = l.keyScanSpans[:0]
	}
	l.tokenHead = 0
	lexerPool.Put(l)
}

// NextToken returns the next token from the input.
//
// The buffered queue is consumed through tokenHead rather than by re-slicing
// the head away: slicing (l.tokens = l.tokens[1:]) advances the slice base, so
// appends would periodically regrow from a zero remaining capacity even with
// the slice pooled. With a head index the slice rewinds to its base on drain
// and the next line's indent/dedent tokens reuse the same storage.
func (l *Lexer) NextToken() (Token, error) {
	if l.buffered {
		if l.tokenHead < len(l.tokens) {
			t := l.tokens[l.tokenHead]
			l.tokenHead++
			if l.tokenHead == len(l.tokens) {
				l.tokens = l.tokens[:0]
				l.tokenHead = 0
				l.buffered = false
			}
			return t, nil
		}
		// Defensive: buffered with an exhausted queue cannot happen (the
		// flag clears on drain), but failing closed here keeps NextToken
		// total instead of indexing out of range.
		l.buffered = false
	}

	if l.eof {
		return Token{Type: TokenEOF, Line: l.line, Column: l.column}, nil
	}

	return l.nextToken()
}

// nextToken reads and returns the next token.
func (l *Lexer) nextToken() (Token, error) {
	// Skip whitespace except newlines
	wsStart := l.pos
	l.skipSpaces()
	// YAML forbids tabs in indentation. handleNewline's indent counter
	// rejects them on continuation lines; this dispatch-side twin catches the
	// first line of input (and any path that bypasses handleNewline), where a
	// leading tab run would otherwise be silently skipped as separation.
	if l.pos > wsStart && l.tabIndentViolation(wsStart) {
		return Token{}, &YAMLError{
			Line:   l.line,
			Column: l.column,
			Message: "tab character in indentation (YAML allows tabs only as separation between tokens, " +
				"never as indentation)",
		}
	}

	if l.pos >= len(l.input) {
		l.eof = true
		// Emit at most ONE pending dedent before EOF: every parser loop
		// also breaks on EOF, so unmatched dedents are never consumed —
		// the machinery exists only to keep the token stream shape regular.
		if len(l.indents) > 1 {
			l.indents = l.indents[:len(l.indents)-1]
			// Column 1 matches the buffered dedent path: l.column here is the
			// trailing indent run's width, and column-sensitive consumers must
			// not mistake the EOF artifact for a more-indented content line.
			return Token{Type: TokenDedent, Line: l.line, Column: 1, Indent: len(l.indents) - 1}, nil
		}
		return Token{Type: TokenEOF, Line: l.line, Column: l.column}, nil
	}

	ch := l.input[l.pos]

	// Handle newlines
	if ch == '\n' {
		return l.handleNewline()
	}

	// Handle carriage return (CRLF or CR only)
	if ch == '\r' {
		// Don't skip here - let handleNewline do it
		return l.handleNewline()
	}

	// Handle document separator
	if ch == '-' && l.isDocumentStart() {
		return l.scanDocumentStart()
	}

	// Handle document end marker
	if ch == '.' && l.isDocumentEnd() {
		return l.scanDocumentEnd()
	}

	// Handle comment
	if ch == '#' {
		return l.scanComment()
	}

	// First structural content of a document fixes that document's root
	// column as the stack base (rootPending). Comments and document markers
	// carry no structure and never adopt; everything past this point (dash,
	// key, scalar) does. l.column is 1-based, the stack holds 0-based widths.
	if l.rootPending {
		l.indents[0] = l.column - 1
		l.rootPending = false
	}

	// Handle array item
	if ch == '-' && l.isDashStart() {
		if err := l.checkSameLineKeyDash(); err != nil {
			return Token{}, err
		}
		return l.scanDash()
	}

	// Handle key-value pair
	if l.isKeyStart() {
		return l.scanKey()
	}

	// Handle value (scalar)
	return l.scanValue()
}

// skipSpaces skips space and tab characters.
func (l *Lexer) skipSpaces() {
	for l.pos < len(l.input) {
		ch := l.input[l.pos]
		if ch == ' ' || ch == '\t' {
			l.pos++
			l.column++
		} else {
			break
		}
	}
}

// handleNewline processes a newline and handles indentation changes.
func (l *Lexer) handleNewline() (Token, error) {
	startLine := l.line
	l.line++
	l.column = 1

	// Skip the newline character(s)
	if l.pos < len(l.input) && l.input[l.pos] == '\r' {
		l.pos++
		if l.pos < len(l.input) && l.input[l.pos] == '\n' {
			l.pos++
		}
	} else if l.pos < len(l.input) && l.input[l.pos] == '\n' {
		l.pos++
	}

	// Count indentation of next line
	newIndent := 0
	// Cached verdict of lineHasContentAfter for the current line's
	// whitespace run: 1 = content ahead, 0 = whitespace-only line, -1 =
	// not yet computed. The scan runs to the line break, so its answer is
	// IDENTICAL for every whitespace position on the same line — evaluating
	// it once per run instead of once per tab removed a quadratic scan
	// (a whitespace-only line of T tabs cost Σ(T−p) ≈ T²/2 byte comparisons;
	// 1000 such 8KB lines burned ~15-35s of CPU at default limits with no
	// error raised — CWE-407). Reset on every line crossing.
	contentAfter := -1
countLoop:
	for l.pos < len(l.input) {
		switch ch := l.input[l.pos]; ch {
		case ' ':
			newIndent++
			l.pos++
			l.column++
		case '\t':
			// YAML forbids tabs in indentation: they may separate tokens on a
			// line but never contribute to indent. The old width-2 arithmetic
			// nested tab-indented lines by aliasing columns, diverging from
			// every real YAML parser (which rejects the file). Whitespace-only
			// lines keep tolerating tabs — they carry no structure.
			if contentAfter < 0 {
				if l.lineHasContentAfter() {
					contentAfter = 1
				} else {
					contentAfter = 0
				}
			}
			if contentAfter == 1 {
				return Token{}, &YAMLError{
					Line:   l.line,
					Column: l.column,
					Message: "tab character in indentation (YAML allows tabs only as separation between tokens, " +
						"never as indentation)",
				}
			}
			l.pos++
			l.column++
		case '\n', '\r':
			// Empty line, continue to next
			if ch == '\r' && l.pos+1 < len(l.input) && l.input[l.pos+1] == '\n' {
				l.pos++
			}
			l.pos++
			l.line++
			l.column = 1
			newIndent = 0
			contentAfter = -1
		default:
			// Any other character ends the indentation run.
			break countLoop
		}
	}

	// Whitespace-only tail (interior blank lines were consumed above; this is
	// the trailing run before EOF): there is no content line for the stack to
	// push or pop against. Treating it as a "line at column 0" would
	// dedent-fail the exact-match rule whenever the document's root column is
	// > 0; the EOF path pops at most one pending dedent itself.
	if l.pos >= len(l.input) {
		return Token{Type: TokenNewline, Line: startLine, Column: l.column}, nil
	}

	// The indent stack holds RAW column counts; a token's level is its
	// stack position, so any strictly deeper column nests one level down
	// regardless of width. The previous newIndent/2 truncation made odd
	// widths alias the enclosing level: a 1-space child became a sibling
	// of its 0-space parent and a 3-space child a sibling of its 2-space
	// parent, silently re-parenting keys in hand-edited files.
	//
	// Comment-only lines never change the indent level. A comment carries no
	// structure, but the indent stack used to push for one anyway — a single
	// "  # note" between two root keys emitted INDENT followed by DEDENT,
	// the DEDENT ended the enclosing map, and every later key was dropped
	// without an error. Skipping the push/pop here keeps the comment
	// attached to the level it is written at.
	if l.pos < len(l.input) && l.input[l.pos] == '#' {
		return Token{Type: TokenNewline, Line: startLine, Column: l.column}, nil
	}

	// No root column yet (blank lines ahead of the first content): no level
	// can push or pop — the next structural token adopts the root instead.
	if l.rootPending {
		return Token{Type: TokenNewline, Line: startLine, Column: l.column}, nil
	}
	// A document-marker line ends the current document whatever its root
	// column: drop every level and re-arm adoption for the next document.
	// Without this, a column-0 marker dedent-fails the exact-match rule when
	// the finished document's root was indented.
	if l.pos < len(l.input) {
		if ch := l.input[l.pos]; (ch == '-' && l.isDocumentStart()) || (ch == '.' && l.isDocumentEnd()) {
			l.resetDocumentRoot()
			return Token{Type: TokenNewline, Line: startLine, Column: l.column}, nil
		}
	}

	currentColumn := l.indents[len(l.indents)-1]

	if newIndent > currentColumn {
		// SECURITY: Limit indent stack depth to prevent unbounded memory growth
		// from malicious YAML with monotonically increasing indentation.
		const maxIndentDepth = 256
		if len(l.indents) >= maxIndentDepth {
			return Token{}, &YAMLError{
				Line:    startLine,
				Column:  l.column,
				Message: fmt.Sprintf("maximum indent depth exceeded (%d)", maxIndentDepth),
			}
		}
		// Indentation increased: one deeper level, whatever the width.
		l.indents = append(l.indents, newIndent)
		l.indent = len(l.indents) - 1
		// Buffer newline and indent
		l.tokens = append(l.tokens, Token{Type: TokenIndent, Line: l.line, Column: 1, Indent: l.indent})
		l.buffered = true
		return Token{Type: TokenNewline, Line: startLine, Column: l.column}, nil
	} else if newIndent < currentColumn {
		// Dedent by column: pop every deeper column, then resume at the
		// enclosing column. Dedents are emitted per NET depth change, not per
		// pop.
		oldDepth := len(l.indents) - 1
		for len(l.indents) > 1 && l.indents[len(l.indents)-1] > newIndent {
			l.indents = l.indents[:len(l.indents)-1]
		}
		// SECURITY: after popping, the dedent column must match the column of
		// an enclosing level exactly. A column matching no level is malformed
		// YAML that yaml.v3 and PyYAML reject; the previous leniency pushed a
		// fresh intermediate level instead, silently re-parenting the key
		// INSIDE the enclosing map a reader sees it outside of — a crafted
		// document could thereby smuggle a key into a namespace its visible
		// structure excludes it from.
		if top := l.indents[len(l.indents)-1]; top != newIndent {
			return Token{}, &YAMLError{
				Line:   l.line,
				Column: newIndent + 1,
				Message: fmt.Sprintf(
					"dedent to column %d does not match any enclosing indentation level (expected %d)",
					newIndent+1, top+1),
			}
		}
		newDepth := len(l.indents) - 1
		l.indent = newDepth

		for i := 0; i < oldDepth-newDepth; i++ {
			l.tokens = append(l.tokens, Token{Type: TokenDedent, Line: l.line, Column: 1, Indent: newDepth})
		}
		if oldDepth > newDepth {
			l.buffered = true
		}
		return Token{Type: TokenNewline, Line: startLine, Column: l.column}, nil
	}

	return Token{Type: TokenNewline, Line: startLine, Column: l.column}, nil
}

// atLineContentStart reports whether l.pos begins its line's content: only
// whitespace (or nothing) precedes it back to a line break or start of
// input. Document markers are recognized only in this position — the old
// "preceded by whitespace" clause also matched the value slot after
// "key: ", where real YAML treats --- and ... as plain scalars, so "a: ..."
// silently loaded an empty value and "a: ---" misreported a second
// document.
func (l *Lexer) atLineContentStart() bool {
	i := l.pos
	for i > 0 && (l.input[i-1] == ' ' || l.input[i-1] == '\t') {
		i--
	}
	if i == 0 {
		return true
	}
	b := l.input[i-1]
	return b == '\n' || b == '\r'
}

// lineHasContentAfter reports whether any non-whitespace character remains on
// the current line at or after l.pos (a comment counts as content).
func (l *Lexer) lineHasContentAfter() bool {
	for i := l.pos; i < len(l.input); i++ {
		switch l.input[i] {
		case ' ', '\t':
			continue
		case '\n', '\r':
			return false
		default:
			return true
		}
	}
	return false
}

// tabIndentViolation reports whether the just-skipped whitespace run
// wsStart..l.pos is line-leading indentation containing a tab in front of
// content — the dispatch-side twin of handleNewline's in-loop rejection.
func (l *Lexer) tabIndentViolation(wsStart int) bool {
	if !l.atLineContentStart() {
		return false
	}
	for i := wsStart; i < l.pos; i++ {
		if l.input[i] == '\t' {
			return l.lineHasContentAfter()
		}
	}
	return false
}

// isDocumentStart checks if current position is a document separator.
func (l *Lexer) isDocumentStart() bool {
	if l.pos+2 >= len(l.input) {
		return false
	}
	// Check for ---
	if l.input[l.pos] == '-' && l.input[l.pos+1] == '-' && l.input[l.pos+2] == '-' {
		if l.atLineContentStart() {
			// Check what follows
			if l.pos+3 >= len(l.input) {
				return true
			}
			next := l.input[l.pos+3]
			return next == ' ' || next == '\t' || next == '\n' || next == '\r'
		}
	}
	return false
}

// scanDocumentStart scans a document separator.
//
// Invariant: a marker is only dispatched from a fresh root state — input
// start, or right after handleNewline's marker branch ran resetDocumentRoot
// — so this scanner performs no stack reset of its own. A new dispatch path
// for markers must preserve that premise or re-arm the root explicitly
// (same contract applies to scanDocumentEnd).
func (l *Lexer) scanDocumentStart() (Token, error) {
	startCol := l.column
	l.pos += 3
	l.column += 3
	return Token{Type: TokenDocumentStart, Line: l.line, Column: startCol}, nil
}

// isDocumentEnd checks if current position is a document end marker (...).
// Mirrors isDocumentStart: the marker must begin its line's content
// (atLineContentStart) and be followed by whitespace or end of input, so
// "...text" and a value-position "..." both stay plain data.
func (l *Lexer) isDocumentEnd() bool {
	if l.pos+2 >= len(l.input) {
		return false
	}
	if l.input[l.pos] == '.' && l.input[l.pos+1] == '.' && l.input[l.pos+2] == '.' {
		if l.atLineContentStart() {
			if l.pos+3 >= len(l.input) {
				return true
			}
			next := l.input[l.pos+3]
			return next == ' ' || next == '\t' || next == '\n' || next == '\r'
		}
	}
	return false
}

// scanDocumentEnd scans a document end marker.
func (l *Lexer) scanDocumentEnd() (Token, error) {
	startCol := l.column
	l.pos += 3
	l.column += 3
	return Token{Type: TokenDocumentEnd, Line: l.line, Column: startCol}, nil
}

// isDashStart checks if dash is start of array item.
func (l *Lexer) isDashStart() bool {
	if l.pos+1 >= len(l.input) {
		return true // Last character dash
	}
	next := l.input[l.pos+1]
	return next == ' ' || next == '\t' || next == '\n' || next == '\r'
}

// checkSameLineKeyDash rejects a block-sequence dash in the value slot of a
// mapping entry ("key: - item"): real YAML does not allow a block sequence
// to start on the same line as its key, and loading it as an array silently
// changed the document's shape. Same-line dashes stay legitimate after a
// parent dash ("- - x", nested sequences) and after a document marker
// ("--- - x"), so the rejection keys on the key's colon being the nearest
// preceding non-space character on the line.
func (l *Lexer) checkSameLineKeyDash() error {
	i := l.pos
	for i > 0 && (l.input[i-1] == ' ' || l.input[i-1] == '\t') {
		i--
	}
	if i > 0 && l.input[i-1] == ':' {
		return &YAMLError{
			Line:   l.line,
			Column: l.column,
			Message: "a block sequence entry (-) cannot start on the same line as its mapping key; " +
				"move the dash to the next line",
		}
	}
	return nil
}

// scanDash scans an array item marker.
func (l *Lexer) scanDash() (Token, error) {
	startCol := l.column
	l.pos++
	l.column++
	return Token{Type: TokenDash, Line: l.line, Column: startCol, Indent: l.indent}, nil
}

// isKeyStart checks if we're at the start of a key, answering from a
// per-line index before falling back to the direct scan.
//
// The underlying scan runs to the FIRST flow-depth-0 ": " or the line break.
// nextToken dispatches it once per token, so a line holding N quoted scalars
// and no later separator re-scanned the identical remainder N times — O(N·L)
// byte comparisons per line (CWE-407), the same quadratic class as the
// whitespace-only-line scan fixed in handleNewline.
//
// The index (buildKeyScanIndex) records, in ONE pass over the current line,
// every bare separator colon and every quoted span the scan would skip. The
// answer for a dispatch at pos is then "first bare colon at or after pos" —
// O(1) amortized via the moving keyScanColon cursor. This is sound only
// while pos sits OUTSIDE every recorded span: from a clean (depth 0, outside
// all spans) state the scan's behavior on the suffix is position-independent.
// Token boundaries always satisfy that (tokens end at depth-0 separators,
// quoted-scalar ends, dashes or line breaks), with ONE exception: the plain
// value scan is quote-blind and can cut at a ':' that the index saw inside a
// quoted span, so the next dispatch lands strictly INSIDE a span — those
// positions fall back to the direct scan (scanKeyStart), which reproduces
// the historical behavior exactly. A position exactly AT a span start takes
// the fast path: the same skip fires there as fired when the index was
// built.
func (l *Lexer) isKeyStart() bool {
	if l.keyScanLine != l.line {
		l.buildKeyScanIndex()
	}
	// Advance the span cursor past spans that ended before pos; dispatch
	// positions are monotonically advancing, so this is O(1) amortized.
	for l.keyScanSpanIdx < len(l.keyScanSpans) && l.keyScanSpans[l.keyScanSpanIdx].end < l.pos {
		l.keyScanSpanIdx++
	}
	if l.keyScanSpanIdx < len(l.keyScanSpans) {
		span := l.keyScanSpans[l.keyScanSpanIdx]
		if span.start < l.pos && l.pos <= span.end {
			verdict, _ := l.scanKeyStart()
			return verdict
		}
	}
	for l.keyScanColon < len(l.keyScanColons) && l.keyScanColons[l.keyScanColon] < l.pos {
		l.keyScanColon++
	}
	return l.keyScanColon < len(l.keyScanColons)
}

// skipQuotedOnLine returns the offset of the closing quote for the quoted
// span opening at s[i], or -1 when no closing quote exists before the line
// break. A backslash cannot escape a line break: the scan stops at the
// backslash so the closing check fails. Shared by scanKeyStart and
// buildKeyScanIndex so the skip rules cannot drift.
func skipQuotedOnLine(s []byte, i int, quote byte) int {
	j := i + 1
	for j < len(s) {
		c := s[j]
		if c == quote || c == '\n' || c == '\r' {
			break
		}
		if c == '\\' {
			if j+1 < len(s) && (s[j+1] == '\n' || s[j+1] == '\r') {
				break
			}
			j++
		}
		j++
	}
	if j < len(s) && s[j] == quote {
		return j
	}
	return -1
}

// buildKeyScanIndex walks the current line once and records every bare
// `": "` separator and every quoted span the key-start scan skips, seeding
// the per-line index isKeyStart answers from. The walk is byte-for-byte the
// same state machine as scanKeyStart (via the shared skipQuotedOnLine
// helper); it merely records instead of stopping at the first separator.
func (l *Lexer) buildKeyScanIndex() {
	l.keyScanLine = l.line
	l.keyScanColons = l.keyScanColons[:0]
	l.keyScanSpans = l.keyScanSpans[:0]
	l.keyScanColon = 0
	l.keyScanSpanIdx = 0

	braceDepth := 0
	for i := l.pos; i < len(l.input); i++ {
		ch := l.input[i]
		if ch == '\n' || ch == '\r' {
			return
		}
		// A '#' after whitespace starts a trailing comment: nothing at or
		// beyond it can be a key separator on this line (scanKey truncates at
		// the same point). Without this, a ": " inside the comment counted as
		// a separator, the line degraded to an empty-value key, and the
		// comment's content was silently dropped.
		if braceDepth == 0 && ch == '#' && isCommentStart(l.input, i) {
			return
		}
		if braceDepth > 0 && ch == '"' {
			// JSON string inside the flow region (see scanKeyStart): record
			// the skipped span, or continue byte-wise when unterminated.
			if end := skipQuotedOnLine(l.input, i, '"'); end != -1 {
				l.keyScanSpans = append(l.keyScanSpans, keyScanSpan{i, end})
				i = end
				continue
			}
			continue
		}
		if ch == ':' && braceDepth == 0 {
			if i+1 >= len(l.input) {
				l.keyScanColons = append(l.keyScanColons, i)
				return
			}
			next := l.input[i+1]
			if next == ' ' || next == '\t' || next == '\n' || next == '\r' {
				l.keyScanColons = append(l.keyScanColons, i)
			}
			continue
		}
		// Quoted key at flow depth 0 (see scanKeyStart): a span only when a
		// closing quote exists on this line.
		if braceDepth == 0 && (ch == '"' || ch == '\'') {
			if end := skipQuotedOnLine(l.input, i, ch); end != -1 {
				l.keyScanSpans = append(l.keyScanSpans, keyScanSpan{i, end})
				i = end
			}
			continue
		}
		if ch == '{' || ch == '[' {
			braceDepth++
		} else if (ch == '}' || ch == ']') && braceDepth > 0 {
			braceDepth--
		}
	}
}

// scanKeyStart performs the full key-start scan for isKeyStart: whether a
// flow-depth-0 key separator lies ahead on this line, and its offset. It is
// the fallback for dispatch positions strictly inside a quoted span, where
// the per-line index is not sound (see isKeyStart).
//
// A ':' followed by whitespace only qualifies as the key separator at flow
// depth 0. Inside an inline JSON/flow region ({"a": 1}) the separator is
// data, so a value that merely embeds such a region — e.g. a cookie string
// carrying g_state={"i_l": 0} — must not be misread as a key.
func (l *Lexer) scanKeyStart() (bool, int) {
	// Look for a colon before newline
	braceDepth := 0
	for i := l.pos; i < len(l.input); i++ {
		ch := l.input[i]
		if ch == '\n' || ch == '\r' {
			return false, -1
		}
		// Same trailing-comment rule as buildKeyScanIndex (the shared
		// state-machine discipline): at flow depth 0 a '#' after whitespace
		// ends the key-start scan — scanKey truncates the key at the same
		// point, so a separator inside the comment is unreachable.
		if braceDepth == 0 && ch == '#' && isCommentStart(l.input, i) {
			return false, -1
		}
		if braceDepth > 0 && ch == '"' {
			// JSON string inside the flow region: skip it so braces and
			// colons within the string do not affect depth tracking. The
			// skip is bounded by the line (skipQuotedOnLine): an unterminated
			// string must not swallow the rest of the input — with no closing
			// quote the scan continues byte-wise, and the outer loop observes
			// the line break itself.
			if end := skipQuotedOnLine(l.input, i, '"'); end != -1 {
				i = end
			}
			continue
		}
		if ch == ':' {
			// Only a colon followed by whitespace (or end of input) is the
			// key separator; the scan stops at the FIRST such colon. A colon
			// glued to a following character — a port ("localhost:8080"), a
			// clock time ("12:30"), a URL path — is plain data, so the scan
			// must continue past it. Returning false there misclassified
			// "localhost:8080: Code=abc" as a value line; its fragments then
			// fell into parseMap's drop branch and the entry vanished with no
			// error (see the parser's mapping-context checks).
			if braceDepth == 0 {
				if i+1 >= len(l.input) {
					return true, i
				}
				next := l.input[i+1]
				if next == ' ' || next == '\t' || next == '\n' || next == '\r' {
					return true, i
				}
			}
			continue
		}
		// Quoted key (only meaningful at flow depth 0: inside a flow region
		// a single quote is plain data — JSON strings use double quotes,
		// which are handled above). The skip is bounded by the line and only
		// happens when a closing quote exists on it: an UNTERMINATED quote
		// ("it's: 1") previously swallowed the rest of the input, the ": "
		// check never fired, and the whole line was silently dropped
		// downstream. With no closing quote the scan simply continues, the
		// colon check classifies the line as a key, and the quote-bearing
		// key then fails key validation — loud, not silent.
		if braceDepth == 0 && (ch == '"' || ch == '\'') {
			if end := skipQuotedOnLine(l.input, i, ch); end != -1 {
				i = end // skip past the closing quote; i++ moves beyond it
			}
		}
		if ch == '{' || ch == '[' {
			braceDepth++
		} else if (ch == '}' || ch == ']') && braceDepth > 0 {
			braceDepth--
		}
	}
	return false, -1
}

// scanKey scans a key token.
func (l *Lexer) scanKey() (Token, error) {
	startLine := l.line
	startCol := l.column

	// Handle quoted keys
	if l.pos < len(l.input) {
		ch := l.input[l.pos]
		if ch == '"' || ch == '\'' {
			str, err := l.scanQuotedString(ch)
			if err != nil {
				return Token{}, err
			}
			// Skip colon and whitespace
			l.skipSpaces()
			if l.pos < len(l.input) && l.input[l.pos] == ':' {
				l.pos++
				l.column++
			}
			return Token{Type: TokenKey, Value: str, Line: startLine, Column: startCol, Indent: l.indent, IsQuoted: true}, nil
		}
	}

	// Indicator characters cannot begin a plain key (YAML spec); see
	// scanValue for the rejection rationale.
	switch l.input[l.pos] {
	case '&', '*', '!':
		return Token{}, &YAMLError{
			Line:    l.line,
			Column:  l.column,
			Message: "YAML anchors, aliases, and tags ('&', '*', '!') are not supported by this parser; restructure the document without them",
		}
	}

	// Unquoted key: scan by index and slice the input once instead of copying
	// byte-by-byte through a pooled buffer. The key goes through the interning
	// cache (see internTrimmedRange) so re-parsed documents reuse key strings.
	contentStart := l.pos
	contentEnd := l.pos
	for l.pos < len(l.input) {
		ch := l.input[l.pos]
		if ch == ':' {
			// Check if colon is followed by space, newline, or end
			if l.pos+1 >= len(l.input) {
				contentEnd = l.pos
				l.pos++
				break
			}
			next := l.input[l.pos+1]
			if next == ' ' || next == '\t' || next == '\n' || next == '\r' {
				contentEnd = l.pos
				l.pos++
				l.column++
				break
			}
		}
		if ch == '\n' || ch == '\r' {
			contentEnd = l.pos
			break
		}
		if ch == '#' && isCommentStart(l.input, l.pos) {
			// Same whitespace rule as scanValue: '#' after whitespace ends the
			// key and starts a comment; '#' mid-token stays part of the key and
			// is then rejected by key validation as an explicit error instead
			// of silently truncating the key.
			contentEnd = l.pos
			break
		}
		l.pos++
		l.column++
		contentEnd = l.pos
	}

	return Token{Type: TokenKey, Value: internTrimmedRange(l.input, contentStart, contentEnd), Line: startLine, Column: startCol, Indent: l.indent}, nil
}

// trimInputRange trims ASCII spaces and tabs (and, defensively, CR/LF) from
// both ends of input[start:end] and returns an exact-size copy.
// It replaces the previous buffered WriteByte round-trip: the scanned region
// can never contain a newline (the scanners stop there), so the same trim
// semantics apply with one allocation and no buffer churn.
//
// SECURITY/RETENTION: the string() copy is deliberate — returning the
// substring input[start:end] would be zero-copy but would keep the entire
// input alive for as long as any token value (and any result-map entry built
// from it) is referenced.
func trimInputRange(input []byte, start, end int) string {
	lo, hi := trimRangeBounds(input, start, end)
	return string(input[lo:hi])
}

// trimRangeBounds returns the [lo,hi) bounds of input[start:end] after
// trimming ASCII spaces and tabs (and, defensively, CR/LF). Shared by
// trimInputRange and internTrimmedRange so the trim semantics cannot drift.
func trimRangeBounds(input []byte, start, end int) (lo, hi int) {
	lo, hi = start, end
	for lo < hi {
		c := input[lo]
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			break
		}
		lo++
	}
	for hi > lo {
		c := input[hi-1]
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			break
		}
		hi--
	}
	return lo, hi
}

// internTrimmedRange trims input[start:end] like trimInputRange and returns
// the key string through the bounded interning cache (InternKeyBytes): YAML
// documents re-parsed with the same keys (a config reloaded at runtime, test
// fixtures) then hit the cache instead of allocating a fresh key string per
// parse — the same treatment .env keys already get in parseLineBytes. Keys
// beyond the intern limit return a fresh exact-size copy, identical to
// trimInputRange.
func internTrimmedRange(input []byte, start, end int) string {
	lo, hi := trimRangeBounds(input, start, end)
	return InternKeyBytes(input[lo:hi])
}

// isCommentStart reports whether the '#' at input[pos] begins a YAML comment.
// Per the YAML spec a comment starts at the beginning of a line or where '#'
// is preceded by whitespace; '#' anywhere else is plain-scalar data. pos == 0
// counts as a comment start (beginning of input/line).
func isCommentStart(input []byte, pos int) bool {
	if pos == 0 {
		return true
	}
	switch input[pos-1] {
	case ' ', '\t', '\n', '\r':
		return true
	}
	return false
}

// scanValue scans a scalar value.
func (l *Lexer) scanValue() (Token, error) {
	startLine := l.line
	startCol := l.column

	// Skip leading spaces
	l.skipSpaces()

	if l.pos >= len(l.input) {
		return Token{Type: TokenEOF, Line: l.line, Column: l.column}, nil
	}

	// Handle quoted strings
	ch := l.input[l.pos]
	if ch == '"' || ch == '\'' {
		str, err := l.scanQuotedString(ch)
		if err != nil {
			return Token{}, err
		}
		return Token{Type: TokenValue, Value: str, Line: startLine, Column: startCol, Indent: l.indent, IsQuoted: true}, nil
	}

	// Handle block scalars (| and >) — GEN-001: they previously scanned as
	// the literal "|" scalar while the parser silently dropped the indented
	// content lines, corrupting multi-line values (certificates, keys)
	// without any error.
	if ch == '|' || ch == '>' {
		if style, chomp, explicit, ok := l.peekBlockHeader(); ok {
			return l.scanBlockScalar(style, chomp, explicit, startLine, startCol)
		}
		// Not a block header (content follows on the same line):
		// plain scalar starting with '|' or '>'.
	}

	// YAML indicator characters cannot begin a plain scalar (YAML spec), and
	// this parser implements neither anchors, aliases, nor tags. Rejecting
	// them loudly replaces the previous behavior of storing "&d" / "*ref" /
	// "!!str 12" verbatim as the value — silent data corruption for any
	// document that used the real YAML features.
	switch ch {
	case '&':
		return Token{}, &YAMLError{
			Line:    l.line,
			Column:  l.column,
			Message: "YAML anchor syntax ('&name') is not supported by this parser; restructure the document without anchors, or quote the value if it is meant as literal text",
		}
	case '*':
		return Token{}, &YAMLError{
			Line:    l.line,
			Column:  l.column,
			Message: "YAML alias syntax ('*name') is not supported by this parser; restructure the document without aliases, or quote the value if it is meant as literal text",
		}
	case '!':
		return Token{}, &YAMLError{
			Line:    l.line,
			Column:  l.column,
			Message: "YAML tag syntax ('!tag') is not supported by this parser; remove the tag, or quote the value if it is meant as literal text",
		}
	}

	// Unquoted value: scan by index and slice the input once instead of
	// copying byte-by-byte through a pooled buffer (see trimInputRange).
	// A ':' (or comment '#') only ends the value at flow depth 0: inside an
	// inline JSON/flow region ({"a": 1}) both are data, so values embedding
	// JSON with ": " separators — e.g. g_state={"i_l": 0} — scan whole.
	contentStart := l.pos
	contentEnd := l.pos
	braceDepth := 0
	inJSONString := false
	for l.pos < len(l.input) {
		ch := l.input[l.pos]
		if ch == '\n' || ch == '\r' {
			contentEnd = l.pos
			break
		}
		if inJSONString {
			// SECURITY/correctness: the escape-pair skip must not swallow a
			// line break. A '\\' directly before '\n'/'\r' is not a supported
			// continuation — treating it as one embedded a raw newline in the
			// stored value (the only plain path that could) and desynced the
			// line counter for every later token. Same rejection vocabulary
			// as scanQuotedString's cross-line check (yaml_lexer.go:1293).
			if ch == '\\' && l.pos+1 < len(l.input) {
				next := l.input[l.pos+1]
				if next == '\n' || next == '\r' {
					return Token{}, &YAMLError{
						Line:    l.line,
						Column:  l.column,
						Message: "unterminated string: a quoted scalar cannot span lines (an escaped line break is not a supported continuation)",
					}
				}
				l.pos++
				l.column++
			}
			if ch == '"' {
				inJSONString = false
			}
		} else if braceDepth > 0 && ch == '"' {
			inJSONString = true
		} else if ch == '{' || ch == '[' {
			braceDepth++
		} else if (ch == '}' || ch == ']') && braceDepth > 0 {
			braceDepth--
		} else if ch == '#' && braceDepth == 0 && isCommentStart(l.input, l.pos) {
			// YAML starts a comment only where '#' is preceded by whitespace
			// (or begins the value). '#' inside a plain scalar — pa#ss,
			// http://host/p#frag — is data, not a comment marker; the same
			// holds inside a flow region, where truncating at " # " would
			// cut an inline JSON string like {"note": "a # b"} in half.
			contentEnd = l.pos
			break
		} else if ch == ':' && braceDepth == 0 {
			// Check if this looks like a nested key (colon followed by space/newline)
			if l.pos+1 < len(l.input) {
				next := l.input[l.pos+1]
				if next == ' ' || next == '\t' || next == '\n' || next == '\r' {
					// This is a key, stop here
					contentEnd = l.pos
					break
				}
			}
		}
		l.pos++
		l.column++
		contentEnd = l.pos
	}

	return Token{Type: TokenValue, Value: trimInputRange(l.input, contentStart, contentEnd), Line: startLine, Column: startCol, Indent: l.indent}, nil
}

// peekBlockHeader reports whether the value starting at l.pos is a block
// scalar header: the style indicator ('|' literal or '>' folded), an
// optional chomping indicator ('+' keep / '-' strip), an optional explicit
// indentation digit (1-9, relative to the parent), optional spaces, an
// optional comment, and then end of line. Anything else on the line means
// the indicator is plain-scalar content ("| text"), and the caller keeps
// its regular scalar scan. Pure lookahead: nothing is consumed.
func (l *Lexer) peekBlockHeader() (style, chomp byte, explicitIndent int, ok bool) {
	i := l.pos
	if i >= len(l.input) || (l.input[i] != '|' && l.input[i] != '>') {
		return 0, 0, 0, false
	}
	style = l.input[i]
	i++
	// YAML 1.2 allows the chomping and indentation indicators in either
	// order ("|-2" and "|2-"): accept each optional slot once, in any
	// order; anything else after them means plain-scalar content.
	for k := 0; k < 2; k++ {
		if chomp == 0 && i < len(l.input) && (l.input[i] == '+' || l.input[i] == '-') {
			chomp = l.input[i]
			i++
			continue
		}
		if explicitIndent == 0 && i < len(l.input) && l.input[i] >= '1' && l.input[i] <= '9' {
			explicitIndent = int(l.input[i] - '0')
			i++
		}
	}
	for i < len(l.input) && (l.input[i] == ' ' || l.input[i] == '\t') {
		i++
	}
	if i < len(l.input) && l.input[i] == '#' {
		for i < len(l.input) && l.input[i] != '\n' && l.input[i] != '\r' {
			i++
		}
	}
	if i >= len(l.input) || l.input[i] == '\n' || l.input[i] == '\r' {
		return style, chomp, explicitIndent, true
	}
	return 0, 0, 0, false
}

// scanBlockScalar consumes a block scalar (GEN-001) whose header starts at
// l.pos and returns it as a QUOTED value token — quoted so flattening
// inserts the text verbatim: no inline-JSON probing, no null/bool/number
// coercion, and interior whitespace (the whole point of a block scalar)
// preserved. Content lines are every following line indented deeper than
// the key's own indentation; blank lines belong to the block at any
// indentation. Scanning stops at the first non-blank line at or below the
// parent indentation, with l.pos rewound onto the newline that ended the
// last consumed line so handleNewline emits the normal newline/dedent
// tokens for the terminator line.
//
// Chomping: '-' strips every trailing newline, '+' keeps them all, and the
// default clips to exactly one. Folding ('>'): a newline between two
// non-empty lines becomes a space, each empty line becomes a newline —
// the more-indented-lines-stay-literal nuance of the spec is deliberately
// simplified away (such lines fold like any other).
func (l *Lexer) scanBlockScalar(style, chomp byte, explicitIndent int, startLine, startCol int) (Token, error) {
	parentIndent := l.indents[len(l.indents)-1]

	// Consume the header: style, chomp, explicit digit, spaces, comment.
	l.pos++
	l.column++
	if chomp != 0 {
		l.pos++
		l.column++
	}
	if explicitIndent > 0 {
		l.pos++
		l.column++
	}
	l.skipSpaces()
	if l.pos < len(l.input) && l.input[l.pos] == '#' {
		for l.pos < len(l.input) && l.input[l.pos] != '\n' && l.input[l.pos] != '\r' {
			l.pos++
			l.column++
		}
	}

	// EOF right after the header: an empty block.
	if l.pos >= len(l.input) {
		return Token{Type: TokenValue, Value: "", Line: startLine, Column: startCol, Indent: l.indent, IsQuoted: true}, nil
	}

	// Consume the header line's newline; remember it as the initial rewind
	// point (an immediately following terminator line means an empty block,
	// and handleNewline must reprocess this newline for that line).
	headerNewline := l.pos
	switch l.input[l.pos] {
	case '\r':
		l.pos++
		if l.pos < len(l.input) && l.input[l.pos] == '\n' {
			l.pos++
		}
	case '\n':
		l.pos++
	}
	l.line++
	l.column = 1
	prevNewline := headerNewline

	var lines []string // content lines, blockIndent stripped
	pendingBlanks := 0 // blank lines waiting to be flushed before content
	blockIndent := -1  // auto-detected from the first content line
	// lastUnterminated records that the final content line ran into EOF
	// without a line break; chomping must not add one the file lacks.
	lastUnterminated := false
	if explicitIndent > 0 {
		blockIndent = parentIndent + explicitIndent
	}

	for l.pos < len(l.input) {
		lineStart := l.pos
		j := lineStart
		for j < len(l.input) && l.input[j] == ' ' {
			j++
		}
		// The line ends at the first '\r' or '\n' — the rest of the lexer
		// (handleNewline, scanKey/scanValue/scanComment) treats a lone CR as
		// a line break, and an '\n'-only stop let CR-only files run every
		// "line" to the next LF, silently swallowing later keys into the
		// scalar body.
		eol := j
		for eol < len(l.input) && l.input[eol] != '\n' && l.input[eol] != '\r' {
			eol++
		}

		if eol == j {
			// Blank line (nothing after the indent run — an empty LF line or
			// a bare CR/CRLF terminator, which carries no content). A final
			// whitespace-only line at EOF ends the block instead.
			if eol >= len(l.input) {
				l.pos = len(l.input)
				break
			}
			l.pos = eol
			if l.input[l.pos] == '\r' {
				l.pos++
				if l.pos < len(l.input) && l.input[l.pos] == '\n' {
					l.pos++
				}
			} else {
				l.pos++
			}
			l.line++
			l.column = 1
			pendingBlanks++
			continue
		}

		indent := j - lineStart
		if indent <= parentIndent {
			// Terminator line at or below the key's indentation: rewind
			// onto the previous line's newline and let the regular
			// machinery re-scan this line. The blank lines consumed since
			// prevNewline each bumped l.line; subtract them too or every
			// later token in the document reports an inflated line number.
			l.pos = prevNewline
			l.line -= 1 + pendingBlanks
			l.column = 1
			break
		}
		if blockIndent == -1 {
			blockIndent = indent
		} else if explicitIndent > 0 && indent < blockIndent {
			return Token{}, &YAMLError{
				Line:    l.line,
				Column:  j - lineStart + 1,
				Message: fmt.Sprintf("block scalar line indented %d spaces, expected at least %d (explicit indentation indicator)", indent, blockIndent),
			}
		} else if indent < blockIndent {
			// Auto-detected block: a line shallower than the detected indent
			// (but deeper than parentIndent) ENDS the block — real YAML ends
			// the scalar there and then rejects the stray indentation. It was
			// previously absorbed with all its leading spaces stripped,
			// silently rewriting an outside line into the scalar body. Rewind
			// onto the previous newline (with the pending-blank correction)
			// so the regular machinery re-scans this line.
			l.pos = prevNewline
			l.line -= 1 + pendingBlanks
			l.column = 1
			break
		}

		// Content line: strip the block indentation. Every line reaching
		// here is at least blockIndent deep, so the strip is uniform. eol
		// already excludes the terminator (it stops AT the first '\r' or
		// '\n'), so no trailing-CR trim is needed.
		start := lineStart + blockIndent
		for k := 0; k < pendingBlanks; k++ {
			lines = append(lines, "")
		}
		pendingBlanks = 0
		lines = append(lines, string(l.input[start:eol]))

		prevNewline = eol
		// Advance past the line terminator, treating "\r\n" as ONE: a plain
		// +1 on CRLF would land on the orphan '\n' and count a phantom
		// blank line per content line.
		l.pos = eol
		if l.pos >= len(l.input) {
			// Content runs to EOF with no terminator: clip/keep must not
			// invent a trailing break the file does not have, and the EOF
			// position/line must stay on this content line.
			lastUnterminated = true
			break
		}
		if l.input[l.pos] == '\r' {
			l.pos++
			if l.pos < len(l.input) && l.input[l.pos] == '\n' {
				l.pos++
			}
		} else {
			l.pos++
		}
		l.line++
		l.column = 1
	}

	// Assemble per style and chomping indicator.
	var b strings.Builder
	if style == '|' {
		for i, ln := range lines {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(ln)
		}
	} else { // '>' folded
		for i, ln := range lines {
			if i == 0 {
				b.WriteString(ln)
				continue
			}
			switch {
			case ln == "":
				b.WriteByte('\n')
			case lines[i-1] == "":
				b.WriteString(ln)
			default:
				b.WriteByte(' ')
				b.WriteString(ln)
			}
		}
	}
	value := b.String()
	hasContent := len(lines) > 0
	switch chomp {
	case '-': // strip: no trailing newline at all
	case '+': // keep: the last line's newline plus every trailing blank
		// The conditional newline terminates the CONTENT; with no content
		// lines the trailing blanks ARE the content and the loop below
		// already emits exactly them ("|+" over two blank lines yields "\n\n",
		// not "\n\n\n" — matches yaml.v3). An unterminated final content
		// line contributes no break (there is none to keep).
		if hasContent && !lastUnterminated {
			b.WriteByte('\n')
		}
		for k := 0; k < pendingBlanks; k++ {
			b.WriteByte('\n')
		}
		value = b.String()
	default: // clip (YAML default): exactly one trailing newline
		// Clip preserves the final line break only when one exists: a final
		// content line that runs into EOF without a break stays unbroken.
		if hasContent && !lastUnterminated {
			value = value + "\n"
		}
	}

	return Token{Type: TokenValue, Value: value, Line: startLine, Column: startCol, Indent: l.indent, IsQuoted: true}, nil
}

// scanQuotedString scans a quoted string.
func (l *Lexer) scanQuotedString(quote byte) (string, error) {
	l.pos++ // Skip opening quote
	l.column++

	buf := getLexerBuffer()
	defer putLexerBuffer(buf)
	for l.pos < len(l.input) {
		ch := l.input[l.pos]
		if ch == quote {
			// YAML single-quoted scalars fold a doubled quote into one
			// literal quote ('it''s' → it's).
			if quote == '\'' && l.pos+1 < len(l.input) && l.input[l.pos+1] == '\'' {
				buf.WriteByte('\'')
				l.pos += 2
				l.column += 2
				continue
			}
			l.pos++
			l.column++
			return buf.String(), nil
		}
		// Escape processing is double-quote-only: YAML single-quoted scalars
		// are literal, so a backslash must survive verbatim. Running the
		// escape switch for them corrupted Windows paths ('C:\Users\app' →
		// C:Usersapp) and could consume the closing quote ('...\' errored
		// as unterminated).
		if quote == '"' && ch == '\\' {
			l.pos++
			l.column++
			if l.pos >= len(l.input) {
				return "", &YAMLError{
					Line:    l.line,
					Column:  l.column,
					Message: "unexpected end of input in escape sequence",
				}
			}
			escaped := l.input[l.pos]
			switch escaped {
			case 'n':
				buf.WriteByte('\n')
			case 't':
				buf.WriteByte('\t')
			case 'r':
				buf.WriteByte('\r')
			case '\\':
				buf.WriteByte('\\')
			case '"':
				buf.WriteByte('"')
			case '\'':
				buf.WriteByte('\'')
			// SECURITY: \0 escape is explicitly rejected at the lexer level for defense in depth.
			// Null bytes can cause:
			// - Log injection (log entries truncated at null byte)
			// - String truncation vulnerabilities in C interop
			// - Bypass of security controls that don't expect nulls
			// This provides early rejection before value validation runs.
			case '0':
				return "", &YAMLError{
					Line:    l.line,
					Column:  l.column,
					Message: "null byte escape (\\0) is not allowed in YAML values",
				}
			case 'u', 'U':
				// \x is deliberately not processed alongside these: two hex
				// digits collide with ordinary text too easily ("C:\x86"),
				// and decoding them would silently rewrite values that rely
				// on the verbatim contract below. \u/\U are wide enough that
				// accidental collisions are unrealistic.
				width := 4
				if escaped == 'U' {
					width = 8
				}
				r, n, ok := l.scanUnicodeEscape(width)
				switch {
				case ok && r == 0:
					// SECURITY: same defense-in-depth as the \0 case above —
					// a \u0000 spelling must not smuggle a null byte past it.
					return "", &YAMLError{
						Line:    l.line,
						Column:  l.column,
						Message: "unicode null escape (\\u0000) is not allowed in YAML values",
					}
				case ok:
					buf.WriteRune(r)
					l.pos += n - 1 // the escape letter is consumed by the shared advance below
					l.column += n - 1
				default:
					// Not a well-formed Unicode escape (bad digits, lone
					// surrogate, truncated at EOF): keep the text verbatim,
					// matching the unknown-escape fallback. This is what
					// keeps Windows paths intact — "C:\Users" has \U followed
					// by non-hex text, fails the decode, and stays literal.
					buf.WriteByte('\\')
					buf.WriteByte(escaped)
				}
			case '\n', '\r':
				// A backslash directly followed by a line break is the YAML
				// escaped-line-break continuation. Folding it is unsupported
				// (multi-line quoted scalars are, per the bare-newline guard
				// below); routing it into the unknown-escape fallback wrote
				// the raw backslash + newline into the value AND consumed the
				// newline without incrementing l.line, permanently skewing
				// every later token position. Error like the bare newline
				// does — loud, not silent.
				return "", &YAMLError{
					Line:    l.line,
					Column:  l.column,
					Message: "unterminated string: a quoted scalar cannot span lines (an escaped line break is not a supported continuation)",
				}
			default:
				// Unknown escape: keep the backslash instead of writing only
				// the escaped character. Dropping it corrupted Windows paths
				// ("C:\Users\x" became "C:Usersx") and any other literal
				// backslash — the same data loss the .env double-quoted
				// parser already avoids by keeping unknown escapes verbatim
				// (see escapeTable's fallback in parser.go). One grammar
				// across both parsers; nothing is silently discarded.
				buf.WriteByte('\\')
				buf.WriteByte(escaped)
			}
			l.pos++
			l.column++
			continue
		}
		if ch == '\n' || ch == '\r' {
			return "", &YAMLError{
				Line:    l.line,
				Column:  l.column,
				Message: "unterminated string",
			}
		}
		buf.WriteByte(ch)
		l.pos++
		l.column++
	}

	return "", &YAMLError{
		Line:    l.line,
		Column:  l.column,
		Message: "unterminated string",
	}
}

// scanUnicodeEscape decodes a \uXXXX or \UXXXXXXXX escape sequence. l.pos
// points at the escape letter; the hex digits follow. It returns the decoded
// rune and the total byte count the escape occupies (letter + digits, plus
// the second \uXXXX half of a valid surrogate pair). ok=false means the text
// is not a well-formed Unicode escape — insufficient digits at EOF, a non-hex
// digit, a lone surrogate, or an out-of-range \U value — and the caller keeps
// the escape verbatim.
func (l *Lexer) scanUnicodeEscape(width int) (r rune, size int, ok bool) {
	if l.pos+width >= len(l.input) {
		return 0, 0, false
	}
	v := uint32(0)
	for k := 1; k <= width; k++ {
		c := l.input[l.pos+k]
		var d uint32
		switch {
		case c >= '0' && c <= '9':
			d = uint32(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint32(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint32(c-'A') + 10
		default:
			return 0, 0, false
		}
		v = v<<4 | d
	}
	size = 1 + width
	if width == 8 {
		if v > 0x10FFFF || (v >= 0xD800 && v <= 0xDFFF) {
			return 0, 0, false
		}
		return rune(v), size, true
	}
	// \uXXXX: a high surrogate must pair with a following \uDC00-\uDFFF.
	if v >= 0xD800 && v <= 0xDBFF {
		base := l.pos + size
		if base+6 > len(l.input) || l.input[base] != '\\' || l.input[base+1] != 'u' {
			return 0, 0, false
		}
		lo := uint32(0)
		for k := 2; k < 6; k++ {
			c := l.input[base+k]
			var d uint32
			switch {
			case c >= '0' && c <= '9':
				d = uint32(c - '0')
			case c >= 'a' && c <= 'f':
				d = uint32(c-'a') + 10
			case c >= 'A' && c <= 'F':
				d = uint32(c-'A') + 10
			default:
				return 0, 0, false
			}
			lo = lo<<4 | d
		}
		if lo < 0xDC00 || lo > 0xDFFF {
			return 0, 0, false
		}
		return rune(0x10000 + ((v - 0xD800) << 10) + (lo - 0xDC00)), size + 6, true
	}
	if v >= 0xDC00 && v <= 0xDFFF {
		return 0, 0, false // lone low surrogate
	}
	return rune(v), size, true
}

// scanComment scans a comment.
func (l *Lexer) scanComment() (Token, error) {
	startLine := l.line
	startCol := l.column
	contentStart := l.pos + 1 // skip '#'
	l.pos++
	l.column++

	contentEnd := l.pos
	for l.pos < len(l.input) {
		ch := l.input[l.pos]
		if ch == '\n' || ch == '\r' {
			contentEnd = l.pos
			break
		}
		l.pos++
		l.column++
		contentEnd = l.pos
	}

	return Token{Type: TokenComment, Value: trimInputRange(l.input, contentStart, contentEnd), Line: startLine, Column: startCol, Indent: l.indent}, nil
}

// tokenSlicePool reuses the token slices produced by tokenization.
// A 100-variable document yields ~300 tokens ≈ 17KB — by far the largest
// single allocation of a YAML parse — so pooling it removes most of the
// per-parse allocation churn. The pool stores *[]Token because Tokenize may
// reallocate while appending; the caller writes the final slice back through
// the pointer before returning it (same pattern as the reader buffers in the
// root package's structured_parser.go).
var tokenSlicePool = sync.Pool{
	New: func() any {
		s := make([]Token, 0, 256)
		return &s
	},
}

// getTokenSlice retrieves a token slice from the pool.
func getTokenSlice() *[]Token {
	p, ok := tokenSlicePool.Get().(*[]Token)
	if !ok {
		s := make([]Token, 0, 256)
		return &s
	}
	return p
}

// putTokenSlice returns a token slice to the pool.
// It drops references to token values (which may hold file contents) so the
// strings can be collected, and discards slices whose capacity exceeds
// MaxPooledYAMLTokenCount to prevent memory bloat.
func putTokenSlice(p *[]Token) {
	if p == nil || *p == nil {
		return
	}
	clear(*p) // drop Value string references
	if cap(*p) > MaxPooledYAMLTokenCount {
		return // too large, let GC reclaim it
	}
	*p = (*p)[:0]
	tokenSlicePool.Put(p)
}

// tokenizeInto tokenizes into the provided slice, reusing its capacity and
// growing it as needed, and returns the (possibly reallocated) slice. On
// error the partially-filled slice is returned alongside the error so pooled
// callers can return it to the pool. Callers that do not pool the token slice
// pass nil.
//
// Pre-allocates for efficiency: a typical line yields ~3 tokens (newline,
// key, value), while single-line flow-style input is better estimated by
// length. Taking the max of both heuristics lands within one growth step of
// the exact count and avoids reallocating the 56-byte-per-token slice
// mid-parse.
func (l *Lexer) tokenizeInto(tokens []Token) ([]Token, error) {
	// Line-count estimate (3 tokens per line + slack), floored by the
	// length-based estimate for inputs with few or no newlines.
	estimatedTokens := bytes.Count(l.input, []byte{'\n'})*3 + 8
	if byLength := len(l.input)/20 + 10; byLength > estimatedTokens {
		estimatedTokens = byLength
	}
	if estimatedTokens > 1024 {
		estimatedTokens = 1024
	}
	if cap(tokens) < estimatedTokens {
		tokens = make([]Token, 0, estimatedTokens)
	}
	tokens = tokens[:0]

	for {
		tok, err := l.NextToken()
		if err != nil {
			return tokens, err
		}
		// SECURITY (SEC-02): fail fast once the token count reaches the hard
		// cap. Every token is ~56 bytes, so tokenizing a size-legal file made
		// of tiny lines would otherwise amplify the input into gigabytes of
		// memory before the parser's MaxVariables check ever runs.
		if len(tokens) >= HardMaxYAMLTokens {
			return tokens, &YAMLError{
				Line:    l.line,
				Column:  l.column,
				Message: fmt.Sprintf("maximum token count exceeded (%d)", HardMaxYAMLTokens),
			}
		}
		tokens = append(tokens, tok)
		if tok.Type == TokenEOF {
			break
		}
	}
	return tokens, nil
}
