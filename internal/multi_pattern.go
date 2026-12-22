// Provides an Aho-Corasick prefilter over the sensitive-data pattern set.

package internal

// SanitizeForLog scans ~190 patterns over its input; profiling the
// audit-enabled parse path (BenchmarkLineParser/prose-audit-on) measured
// that scan at ~17µs per masked line, dominating every audited no-separator
// drop and each per-event value mask. This file builds a compact DFA over
// the same pattern lists so SanitizeForLog can decide with ONE pass whether
// ANY pattern can occur, skipping the per-pattern scans entirely when none
// can. It is a PREFILTER only: when it reports possible, the original
// per-pattern loops run unchanged and produce the output — the DFA never
// decides masking itself.
//
// Equivalence argument (why the fast path is exact):
//   - No false skips: acOut merges the output bits along the failure chain
//     (computed in BFS order below), so acOut[state] is true whenever any
//     pattern ends at the position the state represents. The DFA is the
//     standard full goto-table Aho-Corasick construction, which reaches a
//     state carrying the merged output bit exactly when some pattern ends
//     at the current byte.
//   - No false hits: the DFA accepts only literal occurrences of the
//     registered patterns, so a hit implies indexFoldASCII would find the
//     same occurrence and the per-pattern loops run as before.
//   - Case folding: patterns are stored lowercase; input bytes fold A-Z
//     exactly like indexFoldASCII (+32). Bytes >= 0x80 map to "no code"
//     and reset to the root, mirroring indexFoldASCII's rule that a
//     non-ASCII byte can never participate in a match.

const (
	// acCharset is the byte range the code table covers (ASCII only).
	acCharset = 128
	// acMaxCodes bounds the compacted symbol space: lowercase ASCII letters
	// plus the separator bytes occurring in the pattern set ('=', ':', '-',
	// '.', '@', '_', ' ').
	acMaxCodes = 40
)

// acCodeMap maps a folded input byte to its compacted symbol code, or -1
// when the byte occurs in no pattern. Such bytes reset the automaton to the
// root: no pattern can contain them, so no suffix ending in one is a
// pattern prefix.
var acCodeMap [acCharset]int8

// acDelta is the DFA transition table: state x symbol code -> next state.
// State 0 is the root. One shared flat table bounds the footprint; rows are
// acMaxCodes wide (symbol codes are < acMaxCodes).
var acDelta []int16

// acOut is the merged output bit per state: true when any pattern ends at
// the string position this state represents (self or any failure ancestor).
var acOut []bool

// acStates is the number of DFA states (0 when no patterns are registered).
var acStates int

// acAutomaton builds the automaton over the SanitizeForLog pattern set at
// package init: sanitizePatterns (contiguous "key="/"key:"/"bearer " forms)
// plus sanitizeBareKeys (whitespace-separated layouts). Both scan loops are
// skipped together, so the automaton must cover both sets.
func init() {
	buildSanitizeAutomaton()
}

// buildSanitizeAutomaton compiles the DFA over the two SanitizeForLog
// pattern lists using the standard Aho-Corasick construction: trie insert,
// breadth-first failure links, then full goto-table fill.
func buildSanitizeAutomaton() {
	// Assign symbol codes to the bytes that actually occur in the patterns.
	var used [acCharset]bool
	register := func(patterns []string) {
		for _, p := range patterns {
			for i := 0; i < len(p); i++ {
				used[p[i]] = true
			}
		}
	}
	register(sanitizePatterns)
	register(sanitizeBareKeys)

	// Count and bound the symbol space BEFORE the narrowing conversions
	// below: an over-wide alphabet (or none) leaves the automaton
	// unbuilt and acPatternPossible reports false — the prefilter is
	// disabled and SanitizeForLog falls back to the full per-pattern
	// scans, so a bound trip degrades performance, never masking.
	codes := 0
	for c := 0; c < acCharset; c++ {
		if used[c] {
			codes++
		}
	}
	if codes == 0 || codes > acMaxCodes {
		return // No patterns (or table width exceeded): prefilter stays off.
	}
	code := 0
	for c := 0; c < acCharset; c++ {
		if used[c] {
			acCodeMap[c] = int8(code)
			code++
		} else {
			acCodeMap[c] = -1
		}
	}

	// Trie insertion. States 0..n-1 in creation order; patternEnd marks
	// states that are the end of at least one pattern. The state id space
	// is int16: a trie state exists only at a prefix of some pattern, so
	// the total pattern byte count is an upper bound on the state count —
	// verified up front so the conversion below can never overflow. The
	// build is all-or-nothing: a bound trip (unreachable for the fixed
	// lists) aborts with the automaton unbuilt, keeping the prefilter's
	// no-false-skip invariant — a PARTIAL pattern set could miss real
	// matches, so acStates stays 0 and SanitizeForLog falls back to the
	// full per-pattern scans.
	totalPatternBytes := 1
	for _, p := range sanitizePatterns {
		totalPatternBytes += len(p)
	}
	for _, k := range sanitizeBareKeys {
		totalPatternBytes += len(k)
	}
	if totalPatternBytes >= 32767 {
		return
	}

	patternEnd := []bool{false}

	// trie holds the raw insert edges (-1 = absent) until the BFS pass
	// resolves them into the flat delta table.
	trie := make([][]int16, 1)
	trie[0] = newDeltaRow(codes)
	add := func(p string) bool {
		state := 0
		for i := 0; i < len(p); i++ {
			sym := acCodeMap[p[i]]
			if sym < 0 {
				return false // Not registered (cannot happen for these lists)
			}
			next := trie[state][sym]
			if next < 0 {
				// Bounded by totalPatternBytes above (state count cannot
				// exceed 1 + total pattern bytes), re-checked here so the
				// narrowing conversion is locally guarded.
				if n := len(trie); n < 32767 {
					next = int16(n)
				} else {
					return false
				}
				trie = append(trie, newDeltaRow(codes))
				patternEnd = append(patternEnd, false)
				trie[state][sym] = next
			}
			state = int(next)
		}
		patternEnd[state] = true
		return true
	}
	for _, p := range sanitizePatterns {
		if !add(p) {
			return
		}
	}
	for _, k := range sanitizeBareKeys {
		if !add(k) {
			return
		}
	}

	// BFS over the trie: failure links, full goto fill and merged output
	// bits. The FIFO queue visits states in depth order, so a state's
	// failure target (strictly shallower) is always resolved and its output
	// bit already final when the state is processed.
	nStates := len(trie)
	fail := make([]int16, nStates)
	acOut = make([]bool, nStates)
	acOut[0] = patternEnd[0]

	queue := make([]int16, 0, nStates)
	for sym := 0; sym < codes; sym++ {
		if child := trie[0][sym]; child >= 0 {
			fail[child] = 0
			queue = append(queue, child)
		} else {
			trie[0][sym] = 0 // Root loops back on absent symbols.
		}
	}
	for qi := 0; qi < len(queue); qi++ {
		state := queue[qi]
		f := fail[state]
		acOut[state] = patternEnd[state] || acOut[f]
		row := trie[state]
		frow := trie[f] // Resolved: f is strictly shallower than state.
		for sym := 0; sym < codes; sym++ {
			if child := row[sym]; child >= 0 {
				// Failure link of a child: the state's failure target fed
				// the same symbol (resolved — BFS order).
				fail[child] = frow[sym]
				queue = append(queue, child)
			} else {
				// Full goto-table construction: an absent edge falls
				// through to the failure target's resolved transition.
				row[sym] = frow[sym]
			}
		}
	}

	// Flatten into the shared delta table. Rows are stored at a fixed
	// acMaxCodes stride so the hot lookup needs no per-row bound check.
	acStates = nStates
	acDelta = make([]int16, nStates*acMaxCodes)
	for state, row := range trie {
		copy(acDelta[state*acMaxCodes:state*acMaxCodes+codes], row)
	}
}

// newDeltaRow allocates one absent-filled transition row.
func newDeltaRow(codes int) []int16 {
	row := make([]int16, codes)
	for i := range row {
		row[i] = -1
	}
	return row
}

// acPatternPossible reports whether any SanitizeForLog pattern occurs
// anywhere in s (case-folded ASCII, matching rules identical to
// indexFoldASCII). One DFA pass replaces the ~190 per-pattern scans; a
// false answer here would skip real masking, so the construction above
// pins the merged-output invariant (see the file comment).
func acPatternPossible(s string) bool {
	if acStates == 0 {
		return false // No patterns registered: nothing can match.
	}
	state := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 32
		}
		if c >= acCharset {
			state = 0 // Non-ASCII: cannot participate in any match.
			continue
		}
		code := acCodeMap[c]
		if code < 0 {
			state = 0 // Byte occurs in no pattern.
			continue
		}
		state = int(acDelta[int(state)*acMaxCodes+int(code)])
		if acOut[state] {
			return true
		}
	}
	return false
}
