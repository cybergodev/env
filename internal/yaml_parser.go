// Provides YAML parsing utilities.

package internal

import (
	"fmt"
	"sync"
)

// ValueType represents the type of a YAML value.
type ValueType int

const (
	// ValueTypeScalar represents a scalar value (string, number, bool, null).
	ValueTypeScalar ValueType = iota
	// ValueTypeMap represents a map/object.
	ValueTypeMap
	// ValueTypeArray represents an array/list.
	ValueTypeArray
)

// Value represents a YAML value.
type Value struct {
	Type   ValueType
	Scalar string
	Map    map[string]*Value
	Array  []*Value
	Line   int
	Column int
	// Quoted reports that a ValueTypeScalar came from a quoted token.
	// YAML semantics: quoted scalars are always strings — no null/bool/number
	// coercion, and interior whitespace (including trailing) is significant.
	Quoted bool
	// pooled marks a *Value that ReleaseValue has already returned to
	// valuePool. Constructors clear it on Get; a second ReleaseValue sees
	// it set and returns without putting the node back again — a double
	// Put would leave the same pointer in the pool twice, and a later
	// ParseYAML could then draw one object for two tree positions and
	// build a cycle that ReleaseValue cannot walk.
	pooled bool
}

// valuePool pools *Value nodes to reduce allocation pressure during YAML parsing.
var valuePool = sync.Pool{
	New: func() any {
		return &Value{}
	},
}

// NewScalarValue creates a new scalar value (from pool).
func NewScalarValue(s string, line, col int) *Value {
	v := valuePool.Get().(*Value)
	v.pooled = false
	v.Type = ValueTypeScalar
	v.Scalar = s
	v.Line = line
	v.Column = col
	return v
}

// NewMapValue creates a new map value with pre-allocated capacity (from pool).
func NewMapValue(line, col int) *Value {
	return newMapValueCap(line, col, 8)
}

// newMapValueCap creates a pooled map value whose backing map is sized to
// hold at least size entries, avoiding incremental growth. Used for the
// document root where the entry count is estimable from the token count.
func newMapValueCap(line, col, size int) *Value {
	v := valuePool.Get().(*Value)
	v.pooled = false
	v.Type = ValueTypeMap
	if v.Map == nil {
		v.Map = make(map[string]*Value, size)
	} else {
		// Reuse existing map after clearing
		clear(v.Map)
	}
	v.Line = line
	v.Column = col
	return v
}

// NewArrayValue creates a new array value with pre-allocated capacity (from pool).
func NewArrayValue(line, col int) *Value {
	v := valuePool.Get().(*Value)
	v.pooled = false
	v.Type = ValueTypeArray
	if v.Array == nil {
		v.Array = make([]*Value, 0, 4)
	} else {
		v.Array = v.Array[:0]
	}
	v.Line = line
	v.Column = col
	return v
}

// Parser parses YAML tokens into a Value tree.
type Parser struct {
	tokens    []Token
	pos       int
	maxDepth  int
	dupPolicy DuplicateKeyPolicy
}

// NewYAMLParser creates a new YAML parser with the DuplicateKeyInherit
// policy (each format's historical duplicate-key behavior). Test-only
// convenience: production callers use NewYAMLParserWithPolicy (via
// ParseYAMLWithPolicy / ParseYAMLDocuments / NewYAMLDocumentStream).
func NewYAMLParser(tokens []Token, maxDepth int) *Parser {
	return NewYAMLParserWithPolicy(tokens, maxDepth, DuplicateKeyInherit)
}

// NewYAMLParserWithPolicy creates a new YAML parser. The dupPolicy governs
// duplicate mapping keys within one document (see DuplicateKeyPolicy); the
// zero value keeps the historical last-occurrence-wins behavior.
func NewYAMLParserWithPolicy(tokens []Token, maxDepth int, dupPolicy DuplicateKeyPolicy) *Parser {
	if maxDepth <= 0 {
		// Defensive fallback for direct internal callers; the root package's
		// parsers already substitute defaultStructuredMaxDepth before calling.
		maxDepth = 16
	}
	return &Parser{
		tokens:    tokens,
		maxDepth:  maxDepth,
		dupPolicy: dupPolicy,
	}
}

// Parse parses the tokens and returns the root value of the first document.
// The stream must contain exactly one document: a second '---' separator or
// content left over after the document's end is a hard error — silently
// returning a fraction of the file is worse than failing. Use ParseDocuments
// for multi-document streams.
func (p *Parser) Parse() (*Value, error) {
	root, err := p.parseOneDocument()
	if err != nil {
		return nil, err
	}
	if root == nil {
		// Empty input (or only separators/comments): the historical result
		// is an empty root map, not a "no document" error.
		return NewMapValue(1, 1), nil
	}

	// Single-document epilogue: only the '...' end marker, trailing comment
	// lines, and EOF may follow the root mapping. A second '---' names the
	// multi-document restriction; any leftover key/scalar means the document
	// structure was not fully consumed and the load would hold a fraction of
	// the file — fail loudly instead.
	for {
		p.skipNewlines()
		for p.current().Type == TokenComment {
			p.advance()
			p.skipNewlines()
		}
		if p.isEOF() {
			return root, nil
		}
		switch p.current().Type {
		case TokenDocumentEnd:
			p.advance()
		case TokenDocumentStart:
			return nil, &YAMLError{
				Line:    p.current().Line,
				Column:  p.current().Column,
				Message: "multiple YAML documents are not supported; load one document per file (found a second '---' separator)",
			}
		default:
			tok := p.current()
			return nil, &YAMLError{
				Line:   tok.Line,
				Column: tok.Column,
				Message: "content is not part of any mapping entry (expected 'key: value', '...', " +
					"or end of document)",
			}
		}
	}
}

// ParseDocuments parses every document in the stream and returns them in
// order. Documents are '---'-separated; '...' ends a document, and empty
// documents (adjacent separators, or nothing before EOF) are skipped, so a
// stream of only separators and comments yields no values. The caller MUST
// call ReleaseValue on every returned value when done.
func (p *Parser) ParseDocuments() ([]*Value, error) {
	var docs []*Value
	for {
		root, err := p.nextDocument()
		if err != nil {
			return nil, err
		}
		if root == nil {
			return docs, nil
		}
		docs = append(docs, root)
	}
}

// nextDocument parses the next document from the stream and consumes its
// trailing boundary: EOF ends the stream, '...' ends the current document,
// and a '---' separator opens the next one (the next call's prelude consumes
// it). Content that is none of those — a stray key the root mapping did not
// consume — is a hard error. It returns a nil Value at stream end; the
// caller MUST call ReleaseValue on the returned tree when done. Shared by
// ParseDocuments and the streaming YAMLDocumentStream.
func (p *Parser) nextDocument() (*Value, error) {
	root, err := p.parseOneDocument()
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, nil
	}

	p.skipNewlines()
	for p.current().Type == TokenComment {
		p.advance()
		p.skipNewlines()
	}
	switch {
	case p.isEOF():
	case p.current().Type == TokenDocumentEnd:
		p.advance()
	case p.current().Type == TokenDocumentStart:
		// consumed by the next call's prelude
	default:
		tok := p.current()
		return nil, &YAMLError{
			Line:   tok.Line,
			Column: tok.Column,
			Message: "content is not part of any mapping entry (expected '---', '...', " +
				"or end of document)",
		}
	}
	return root, nil
}

// skipDocumentPrelude consumes separator markers, newlines, and comment-only
// lines in any order. It reports whether document content follows.
func (p *Parser) skipDocumentPrelude() bool {
	for !p.isEOF() {
		switch p.current().Type {
		case TokenDocumentStart, TokenDocumentEnd:
			p.advance()
		case TokenNewline:
			p.skipNewlines()
		case TokenComment:
			p.advance()
			p.skipNewlines()
		default:
			return true
		}
	}
	return false
}

// parseOneDocument parses the next document from the stream. It returns a
// nil Value when the stream holds no more document content (only separators,
// comments, or nothing); boundary tokens are left in place for the caller to
// classify.
func (p *Parser) parseOneDocument() (*Value, error) {
	// Depth guard for directly-constructed parsers (NewYAMLParserWithPolicy
	// normalizes non-positive values, so constructor callers never hit this).
	if p.maxDepth <= 0 {
		return nil, &YAMLError{
			Message: fmt.Sprintf("maximum nesting depth exceeded (%d)", p.maxDepth),
		}
	}

	if !p.skipDocumentPrelude() {
		return nil, nil
	}

	// A root-level sequence ("- a\n- b") is not a mapping: parseMap would
	// fall into its TokenDash "shouldn't happen" break and silently return
	// an EMPTY map, loading the whole document as zero variables with no
	// error. Fail loudly instead. (JSON flattens root arrays to _0.._N
	// keys; giving YAML sequences the same treatment would be a larger
	// semantic change.)
	if p.current().Type == TokenDash {
		return nil, &YAMLError{
			Line:    p.current().Line,
			Column:  p.current().Column,
			Message: "YAML document root must be a mapping, not a sequence",
		}
	}

	return p.parseMap(0, 0)
}

// parseMap parses a YAML map.
func (p *Parser) parseMap(depth, expectedIndent int) (*Value, error) {
	var root *Value
	if depth == 0 {
		// Root document map: pre-size from ROOT-KEY EVIDENCE (TokenKey tokens
		// at indent level 0 — the exact entry count for flat documents, so
		// they keep the growth-free path) instead of the total token count:
		// a deeply nested document can hold HardMaxYAMLTokens tokens under a
		// handful of root keys, and a token-proportional hint over-allocated
		// exactly those documents, whose near-empty root then retained its
		// oversized backing in the value pool across parses.
		//
		// The scan is bounded to THIS document (from p.pos to the next
		// document separator): a document's root keys cannot follow its own
		// separator, and the whole-stream scan made multi-document parsing
		// quadratic — every document's parseMap re-walked every token in
		// the stream, and the cross-document count inflated each root map's
		// allocation past the pool-retention gate's len proxy.
		rootKeys := 0
		for i := p.pos; i < len(p.tokens); i++ {
			t := p.tokens[i]
			if t.Type == TokenDocumentStart || t.Type == TokenDocumentEnd {
				break
			}
			if t.Type == TokenKey && t.Indent == 0 {
				rootKeys++
			}
		}
		root = newMapValueCap(p.currentLine(), p.currentColumn(), rootKeys)
	} else {
		root = NewMapValue(p.currentLine(), p.currentColumn())
	}

	// lastInlineScalar tracks whether the most recent mapping entry took its
	// value from an inline TokenValue (same line as the key); lastKeyColumn
	// holds that key's own column. The loop-top indent guard uses both: an
	// indent whose following content sits STRICTLY deeper than the key is
	// invalid YAML (a scalar has no nested block) that previously hoisted the
	// block one level up and silently dropped every sibling after its dedent.
	// An indent whose content sits at the KEY'S OWN column is the legitimate
	// shape of sequence-item maps ("- name: x" puts the item map's keys deeper
	// than the dash but level with each other) and keeps the old path.
	lastInlineScalar := false
	lastKeyColumn := 0

	for !p.isEOF() {
		// Skip newlines
		p.skipNewlines()

		if p.isEOF() {
			break
		}

		// Check for document start
		if p.current().Type == TokenDocumentStart {
			break
		}

		// Check for document end marker (left unconsumed; the caller's
		// epilogue or ParseDocuments consumes it at the boundary).
		if p.current().Type == TokenDocumentEnd {
			break
		}

		// Check for dedent (end of this map)
		if p.current().Type == TokenDedent {
			p.advance()
			break
		}

		// Check indentation
		currentIndent := p.current().Indent
		if currentIndent < expectedIndent {
			// End of current map level
			break
		}

		// Skip indents
		if p.current().Type == TokenIndent {
			// Only a real content token (a nested mapping key) triggers the
			// guard: the EOF-path dedent carries the trailing indent run's
			// width in Column and would otherwise reject a valid document
			// like "a: 1\n   " (same type check as parseArray's guard).
			if lastInlineScalar && p.pos+1 < len(p.tokens) &&
				p.tokens[p.pos+1].Type == TokenKey &&
				p.tokens[p.pos+1].Column > lastKeyColumn {
				return nil, &YAMLError{
					Line:   p.current().Line,
					Column: p.current().Column,
					Message: "a mapping entry with an inline scalar value cannot be followed by a more-indented line " +
						"(invalid YAML nesting)",
				}
			}
			p.advance()
			continue
		}

		// Parse key-value pair or array item
		if p.current().Type == TokenKey {
			key := p.current().Value
			keyLine := p.current().Line
			keyColumn := p.current().Column
			p.advance()

			// The value forms below decide both; the loop-top indent guard
			// consumes them.
			lastInlineScalar = false
			lastKeyColumn = keyColumn

			// An empty key ("": v, or a fragment left by a line that lost its
			// own key) would be stored under an empty name and then rejected
			// by key validation with a message that names neither the line nor
			// the cause. YAML requires a non-empty key; fail here, where the
			// position is still known.
			if key == "" {
				return nil, &YAMLError{
					Line:    keyLine,
					Column:  keyColumn,
					Message: "mapping key is empty (expected 'key: value')",
				}
			}

			// Skip newlines after colon. Whether one was skipped decides how a
			// following key token is interpreted: after a newline it is the
			// next sibling entry ("key:" with an empty value), while on the
			// same line the scalar itself carried a ": " and the mapping is
			// malformed (see the TokenKey branch below).
			sawNewline := !p.isEOF() && p.current().Type == TokenNewline
			p.skipNewlines()

			var value *Value
			var err error

			if p.isEOF() {
				value = NewScalarValue("", p.currentLine(), p.currentColumn())
			} else if p.current().Type == TokenIndent {
				// Nested structure
				p.advance()
				value, err = p.parseNestedValue(depth+1, currentIndent+1)
			} else if p.current().Type == TokenValue {
				value = p.scalarFromToken()
				lastInlineScalar = true
			} else if p.current().Type == TokenComment {
				// Comment line(s) directly after the colon. A nested block
				// may still follow after the newline and any further comment
				// lines (see consumeCommentsAfterKey).
				switch p.consumeCommentsAfterKey() {
				case afterKeyIndent:
					value, err = p.parseNestedValue(depth+1, currentIndent+1)
				case afterKeyDash:
					// Same-column sequence layout: the dash sits at the key's
					// own column, so no Indent token separates it — route the
					// array at the key's own indent, exactly like the direct
					// TokenDash branch below.
					value, err = p.parseArray(depth+1, currentIndent)
				default:
					value = NewScalarValue("", p.currentLine(), p.currentColumn())
				}
			} else if p.current().Type == TokenDash {
				// Sequence as value. A dash in the same column as its key is
				// one of YAML's two legal sequence layouts — "m:\n- a" at the
				// key's own indent and "outer:\n  m:\n  - a" at the nested
				// key's deeper column — so the array starts at currentIndent,
				// not currentIndent+1. The +1 form rejected both layouts
				// whenever no Indent token separated the key from the dash
				// ("sequence item not allowed in mapping context" on the most
				// common list forms).
				value, err = p.parseArray(depth+1, currentIndent)
			} else if p.current().Type == TokenKey {
				// A key after a newline is the next sibling entry: the value
				// here is empty ("key:" followed by "other: v"). The token is
				// left in place for the loop to consume as that entry.
				if !sawNewline {
					// A second key on the SAME line as this one: the plain
					// scalar contained a ':' that the lexer read as a
					// separator (for example "k: a: b"). YAML rejects a
					// block-mapping value that itself contains ": " — PyYAML
					// reports "mapping values are not allowed here". Building
					// an inline nested map here (the previous behavior)
					// silently turned one value into two entries: a Set-Cookie
					// such as "apnews.com: sid=1; Expires: Wed, ..." became
					// APNEWS.COM="" plus EXPIRES="Wed, ...". Fail loudly
					// instead; the fix at the call site is to quote the value.
					return nil, &YAMLError{
						Line:   keyLine,
						Column: keyColumn,
						Path:   key,
						Message: "a plain value may not contain ': ' (a colon followed by whitespace); " +
							"quote the value ('...' or \"...\") to keep it literal",
					}
				}
				value = NewScalarValue("", keyLine, p.current().Column)
			} else {
				value = NewScalarValue("", p.currentLine(), p.currentColumn())
			}

			if err != nil {
				return nil, err
			}

			// Resolve duplicate mapping keys per the configured policy.
			// Inherit and LastWins keep the historical last-occurrence-wins
			// behavior (plain map assignment); FirstWins keeps the existing
			// entry and Error rejects the document.
			if _, exists := root.Map[key]; exists {
				switch p.dupPolicy {
				case DuplicateKeyError:
					return nil, &YAMLError{
						Path:    MaskKey(key),
						Line:    keyLine,
						Message: "duplicate mapping key",
						Err:     ErrDuplicateKey,
					}
				case DuplicateKeyFirstWins:
					// Return the freshly parsed (losing) subtree to the pool;
					// it is a disjoint tree from the kept value.
					ReleaseValue(value)
					continue
				}
			}

			root.Map[key] = value
		} else if p.current().Type == TokenDash {
			// A sequence item at mapping level is malformed YAML — the
			// root case ("- a" as the first token, covered by the dedicated
			// check in parseDocument) and the mid-document case
			// ("key: 1\n- b") both land here. parseMap previously broke,
			// silently dropping the item and everything after it.
			return nil, &YAMLError{
				Line:    p.current().Line,
				Column:  p.current().Column,
				Message: "sequence item not allowed in mapping context (YAML root must be a mapping)",
			}
		} else if p.current().Type == TokenComment {
			p.advance()
		} else {
			// A line in mapping context that opened no mapping entry: a bare
			// scalar line ("hello") or a fragment left after a value was
			// terminated early — including a quoted value whose line carries
			// no 'key: ' separator ("KEY=\"a: b\""), which the scanner
			// classifies as a value line and truncates at the interior ": ".
			// parseMap used to advance past it, so the data disappeared with
			// no error while the load reported success and the audit trail
			// recorded a clean parse — whereas the .env parser audits every
			// separator-less line it drops. Fail loudly: a line that is not
			// part of the mapping makes the document malformed, and silently
			// loading a fraction of it is worse.
			tok := p.current()
			return nil, &YAMLError{
				Line:   tok.Line,
				Column: tok.Column,
				Message: "line is not part of a mapping entry (expected 'key: value'); " +
					"a plain scalar containing ': ' is invalid YAML — provide a 'key: ' separator and quote the value",
			}
		}
	}

	return root, nil
}

// afterKeyComments names what follows the comment lines after a key's colon.
type afterKeyComments int

const (
	// afterKeyNone: no nested block follows the comments — the key's value is empty.
	afterKeyNone afterKeyComments = iota
	// afterKeyIndent: a nested block follows; its opening Indent token has
	// been consumed and the caller parses at currentIndent+1.
	afterKeyIndent
	// afterKeyDash: a dash sits at the key's own column (no Indent token is
	// emitted for it); the caller parses an array at the key's own indent.
	afterKeyDash
)

// consumeCommentsAfterKey advances past the comment lines that may follow a
// key's colon (e.g. "key: # comment") and reports what structure follows.
//
// This is the single implementation of the comment/newline/nested sequencing
// rules for values after a key. parseMap's early skipNewlines (run right
// after the key) already consumes a bare "key:\n  nested" sequence, so this
// helper only fires for comments — the former TokenNewline branch in the
// value chain was unreachable after that skip and has been removed.
func (p *Parser) consumeCommentsAfterKey() afterKeyComments {
	for p.current().Type == TokenComment {
		p.advance()
	}
	if p.current().Type != TokenNewline {
		return afterKeyNone
	}
	p.skipNewlines()
	for p.current().Type == TokenComment {
		p.advance()
		p.skipNewlines()
	}
	if p.current().Type == TokenIndent {
		p.advance()
		return afterKeyIndent
	}
	if p.current().Type == TokenDash {
		// Same-column sequence layout ("key: # c\n- a"): the dash shares the
		// key's column, so the newline handler emitted no Indent token.
		// Previously the dash fell through to "no nested block" and the loop
		// then failed the whole document with a misleading "sequence item not
		// allowed in mapping context". Leave the dash in place; the caller
		// routes it exactly like the direct TokenDash branch.
		return afterKeyDash
	}
	return afterKeyNone
}

// parseNestedValue parses a nested value (could be map, array, or scalar).
func (p *Parser) parseNestedValue(depth, expectedIndent int) (*Value, error) {
	if depth >= p.maxDepth {
		return nil, &YAMLError{
			Message: fmt.Sprintf("maximum nesting depth exceeded (%d)", p.maxDepth),
		}
	}

	p.skipNewlines()

	if p.isEOF() {
		return NewScalarValue("", p.currentLine(), p.currentColumn()), nil
	}

	// Check if we have a nested structure
	if p.current().Type == TokenIndent {
		p.advance()
	}

	// Skip comments iteratively (not recursively to avoid stack overflow
	// on pathological input with many consecutive comments).
	// After each comment, re-skip newlines and indents since the recursive
	// version would re-enter the function and handle those.
	for p.current().Type == TokenComment {
		p.advance()
		p.skipNewlines()
		if p.current().Type == TokenIndent {
			p.advance()
		}
	}

	// Check what follows
	if p.current().Type == TokenKey {
		return p.parseMap(depth, expectedIndent)
	} else if p.current().Type == TokenDash {
		return p.parseArray(depth, expectedIndent)
	} else if p.current().Type == TokenValue {
		return p.scalarFromToken(), nil
	} else if p.current().Type == TokenDedent {
		// The nested block turned out to be empty (e.g. it held only
		// comments) and this Dedent closes it. Consume it here so the
		// caller resumes at the dedented level — leaving it unconsumed
		// made the next map up treat its own scope as ended and silently
		// dropped sibling keys after the comment block.
		p.advance()
		return NewScalarValue("", p.currentLine(), p.currentColumn()), nil
	}

	return NewScalarValue("", p.currentLine(), p.currentColumn()), nil
}

// parseArray parses a YAML array.
func (p *Parser) parseArray(depth, expectedIndent int) (*Value, error) {
	if depth >= p.maxDepth {
		return nil, &YAMLError{
			Message: fmt.Sprintf("maximum nesting depth exceeded (%d)", p.maxDepth),
		}
	}

	root := NewArrayValue(p.currentLine(), p.currentColumn())

	// lastInlineItem tracks whether the most recent sequence item was an
	// inline scalar; the loop-top indent guard uses it below (see the branch
	// comment).
	lastInlineItem := false

	for !p.isEOF() {
		p.skipNewlines()

		if p.isEOF() {
			break
		}

		// Check for document start
		if p.current().Type == TokenDocumentStart {
			break
		}

		// Check for document end marker (left unconsumed; the caller's
		// boundary handling consumes it).
		if p.current().Type == TokenDocumentEnd {
			break
		}

		// Check for dedent
		if p.current().Type == TokenDedent {
			p.advance()
			break
		}

		// Check indentation
		currentIndent := p.current().Indent
		if currentIndent < expectedIndent {
			break
		}

		// Skip indents
		if p.current().Type == TokenIndent {
			if lastInlineItem && p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].Type == TokenKey {
				// A scalar sequence item followed by a MORE-indented mapping
				// line is invalid YAML (the key has no place in the array):
				// the loop used to skip the indent, the key then broke the
				// array, and the entry was hoisted into the parent mapping
				// silently. A deeper DASH keeps the old lenient path (it is
				// read as a nested sequence), hence the lookahead probe.
				return nil, &YAMLError{
					Line:   p.current().Line,
					Column: p.current().Column,
					Message: "a sequence item with an inline scalar value cannot be followed by a more-indented mapping line " +
						"(invalid YAML nesting)",
				}
			}
			p.advance()
			continue
		}

		// Check for dash (array item)
		if p.current().Type == TokenDash {
			p.advance()

			// Reset per item; the inline-scalar form sets it below.
			lastInlineItem = false

			// A same-line comment after the dash carries no item value; skip
			// it so it does not fall into the unknown-token fallback below
			// (which would silently emit an empty item).
			for p.current().Type == TokenComment {
				p.advance()
			}

			var value *Value
			var err error

			if p.isEOF() {
				value = NewScalarValue("", p.currentLine(), p.currentColumn())
			} else if p.current().Type == TokenNewline {
				// Multi-line array item. Comment-only lines between the dash
				// and its item emit no Indent token (the lexer never pushes
				// indent for them), so the comments must be skipped before the
				// Indent check — otherwise the item silently empties and the
				// following keys hoist into the parent mapping.
				p.advance()
				p.skipNewlines()
				for p.current().Type == TokenComment {
					p.advance()
					p.skipNewlines()
				}
				if p.current().Type == TokenIndent {
					p.advance()
					value, err = p.parseNestedValue(depth+1, currentIndent+1)
				} else {
					value = NewScalarValue("", p.currentLine(), p.currentColumn())
				}
			} else if p.current().Type == TokenIndent {
				p.advance()
				value, err = p.parseNestedValue(depth+1, currentIndent+1)
			} else if p.current().Type == TokenValue {
				value = p.scalarFromToken()
				lastInlineItem = true
			} else if p.current().Type == TokenKey {
				// Map as array item (KEY at same indent level as DASH)
				value, err = p.parseMap(depth+1, currentIndent)
			} else if p.current().Type == TokenDash {
				// Nested array. In "- - a" the second dash sits at the SAME
				// indent level as the first (no Indent token separates them),
				// so the nested array starts at currentIndent — the previous
				// currentIndent+1 made the nested array's own first dash fail
				// its indent guard, yielding an empty item and letting the
				// scalars spill into the outer array.
				value, err = p.parseArray(depth+1, currentIndent)
			} else {
				value = NewScalarValue("", p.currentLine(), p.currentColumn())
			}

			if err != nil {
				return nil, err
			}

			root.Array = append(root.Array, value)
		} else if p.current().Type == TokenComment {
			p.advance()
		} else {
			// Not an array item, end of array
			break
		}
	}

	return root, nil
}

// eofToken is the shared end-of-input sentinel returned by current().
// It is read-only: parsers never mutate tokens.
var eofToken = Token{Type: TokenEOF}

// scalarFromToken creates a scalar Value from the current TokenValue token,
// preserving the token's quoting flag (a quoted scalar must never be
// type-coerced downstream — see Value.Quoted), and advances past it.
func (p *Parser) scalarFromToken() *Value {
	tok := p.current()
	v := NewScalarValue(tok.Value, tok.Line, tok.Column)
	v.Quoted = tok.IsQuoted
	p.advance()
	return v
}

// current returns a pointer to the current token.
// The tokens slice is never mutated during parsing, so the pointer stays
// valid until the next advance(). Returning a pointer avoids copying the
// 56-byte Token struct on every check — current() is called several times
// per token in the parse loops, making those copies a measured hotspot.
func (p *Parser) current() *Token {
	if p.pos >= len(p.tokens) {
		return &eofToken
	}
	return &p.tokens[p.pos]
}

// advance moves to the next token.
func (p *Parser) advance() {
	if p.pos < len(p.tokens) {
		p.pos++
	}
}

// isEOF checks if we've reached the end of tokens.
func (p *Parser) isEOF() bool {
	return p.pos >= len(p.tokens) || p.tokens[p.pos].Type == TokenEOF
}

// currentLine returns the current line number.
func (p *Parser) currentLine() int {
	if p.isEOF() {
		return 0
	}
	return p.tokens[p.pos].Line
}

// currentColumn returns the current column number.
func (p *Parser) currentColumn() int {
	if p.isEOF() {
		return 0
	}
	return p.tokens[p.pos].Column
}

// skipNewlines skips newline tokens.
func (p *Parser) skipNewlines() {
	for !p.isEOF() && p.current().Type == TokenNewline {
		p.advance()
	}
}

// maxPooledValueChildren bounds the container a pooled Value node may retain
// after ReleaseValue. Re-making the per-node map was a measurable share of
// YAML parse allocations (every map/array node allocated a fresh container on
// its next use); retaining the CLEARED container makes the next NewMapValue /
// NewArrayValue reuse it. Larger containers are dropped so one huge document
// cannot inflate every pooled node permanently.
const maxPooledValueChildren = 64

// ReleaseValue recursively returns a Value tree to the pool.
// After calling this, the Value and all its children must not be accessed.
//
// SECURITY: retained maps and arrays are fully cleared — clear() removes every
// key string (file content) from the map, and the array's whole capacity is
// zeroed so no stale *Value pins a pooled (possibly reused) node.
func ReleaseValue(v *Value) {
	if v == nil || v.pooled {
		return
	}
	switch v.Type {
	case ValueTypeMap:
		for _, child := range v.Map {
			ReleaseValue(child)
		}
		if len(v.Map) > maxPooledValueChildren {
			v.Map = nil
		} else {
			clear(v.Map)
		}
	case ValueTypeArray:
		for _, child := range v.Array {
			ReleaseValue(child)
		}
		if cap(v.Array) > maxPooledValueChildren {
			v.Array = nil
		} else {
			clear(v.Array[:cap(v.Array)])
			v.Array = v.Array[:0]
		}
	}
	v.Scalar = ""
	v.Quoted = false
	v.Type = ValueTypeScalar
	v.pooled = true
	valuePool.Put(v)
}

// ParseYAML parses YAML input and returns a Value tree.
// The caller MUST call ReleaseValue on the returned tree when done
// to return nodes to the pool and prevent memory growth.
//
// Test-only convenience: production callers use ParseYAMLWithPolicy (the
// root package's parsers always pass an explicit policy).
//
// Duplicate mapping keys resolve to the last occurrence. The YAML
// specification requires an error here; this parser is deliberately lenient
// (the .env parser similarly tolerates duplicates, skipping them). Use
// ParseYAMLWithPolicy to select a different resolution.
func ParseYAML(data []byte, maxDepth int) (*Value, error) {
	return ParseYAMLWithPolicy(data, maxDepth, DuplicateKeyInherit)
}

// ParseYAMLWithPolicy parses YAML input with an explicit duplicate-key
// policy (see DuplicateKeyPolicy). Release rules match ParseYAML.
func ParseYAMLWithPolicy(data []byte, maxDepth int, dupPolicy DuplicateKeyPolicy) (*Value, error) {
	tokens, release, err := tokenizeYAML(data)
	if err != nil {
		return nil, err
	}
	parser := NewYAMLParserWithPolicy(tokens, maxDepth, dupPolicy)
	value, perr := parser.Parse()
	release()
	if perr != nil {
		return nil, perr
	}
	return value, nil
}

// ParseYAMLDocuments parses every document in a multi-document stream and
// returns the trees in document order. Empty documents are skipped. The
// caller MUST call ReleaseValue on every returned value when done to return
// nodes to the pool and prevent memory growth.
func ParseYAMLDocuments(data []byte, maxDepth int, dupPolicy DuplicateKeyPolicy) ([]*Value, error) {
	tokens, release, err := tokenizeYAML(data)
	if err != nil {
		return nil, err
	}
	parser := NewYAMLParserWithPolicy(tokens, maxDepth, dupPolicy)
	values, perr := parser.ParseDocuments()
	release()
	if perr != nil {
		return nil, perr
	}
	return values, nil
}

// YAMLDocumentStream yields a multi-document stream one document at a time.
// The token stream is built once up front (the caller's size checks bound
// it); Next parses lazily, so each document's tree exists only until the
// caller releases it.
type YAMLDocumentStream struct {
	parser  *Parser
	release func()
	closed  bool
}

// NewYAMLDocumentStream tokenizes data and returns a lazy document stream.
// Release must be called exactly once when done — it recycles the pooled
// token slice, after which Next reports the stream as ended.
func NewYAMLDocumentStream(data []byte, maxDepth int, dupPolicy DuplicateKeyPolicy) (*YAMLDocumentStream, error) {
	tokens, release, err := tokenizeYAML(data)
	if err != nil {
		return nil, err
	}
	return &YAMLDocumentStream{
		parser:  NewYAMLParserWithPolicy(tokens, maxDepth, dupPolicy),
		release: release,
	}, nil
}

// Next returns the next document tree, or a nil Value at stream end. The
// caller MUST call ReleaseValue on the returned tree when done.
func (s *YAMLDocumentStream) Next() (*Value, error) {
	if s.closed {
		return nil, nil
	}
	return s.parser.nextDocument()
}

// Release recycles the stream's pooled token slice. Trees previously
// returned by Next must already have been released by the caller. Idempotent.
func (s *YAMLDocumentStream) Release() {
	if s.closed {
		return
	}
	s.closed = true
	s.release()
}

// tokenizeYAML tokenizes data with a pooled lexer and a pooled token slice.
// Lex runs directly over the caller's buffer (no full-file copy): every
// token value is copied out as an independent string during tokenization, so
// aliasing data is safe for the duration of the call. The returned release
// func recycles the token slice and must be called exactly once, after
// parsing; tokens must not be retained past it.
func tokenizeYAML(data []byte) (tokens []Token, release func(), err error) {
	lexer := newYAMLLexer(data)
	// Seed tokenization with a pooled token slice — the largest per-parse
	// allocation (see tokenSlicePool).
	tokensPtr := getTokenSlice()
	tokens, err = lexer.tokenizeInto(*tokensPtr)
	*tokensPtr = tokens // tokenizeInto may reallocate; pool the final slice
	lexer.release()
	if err != nil {
		putTokenSlice(tokensPtr)
		return nil, nil, err
	}
	return tokens, func() { putTokenSlice(tokensPtr) }, nil
}
