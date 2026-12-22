// Provides sensitive key detection and masking utilities.

package internal

import (
	"sort"
	"strings"
	"unicode/utf8"
)

// Patterns defines patterns that indicate sensitive data.
// This is the single source of truth for sensitive key detection.
// Keys containing these patterns (case-insensitive) will be masked in logs and errors.
var Patterns = []string{
	// Authentication & Authorization
	"PASSWORD",
	"PASSWD", // distinct spelling: PASSWORD does not contain PASSWD
	"SECRET",
	"TOKEN",
	"AUTH",
	"CREDENTIAL",
	"PASSPHRASE",
	"SESSION",
	"COOKIE",

	// API & Keys
	"API_KEY",
	"APIKEY",
	"ACCESS_KEY",
	"SECRET_KEY",
	"PRIVATE_KEY",
	"PUBLIC_KEY", // May contain paired private key context
	"KEYSTORE",

	// Encryption & Security
	"PRIVATE",
	"ENCRYPTION_KEY",
	"ENCRYPT_KEY",
	"DECRYPT_KEY",
	"SIGNING_KEY",
	"SIGN_KEY",
	"VERIFY_KEY",
	"CERT", // covers CERTIFICATE and certificate-path keys
	"SALT",
	"NONCE",

	// Financial & Personal (PII)
	"SSN",
	"SOCIAL_SECURITY",
	"CREDIT_CARD",
	"CREDITCARD", // separator-free spelling: CREDIT_CARD is not a substring of it
	"CARD_NUMBER",
	"CARDNUMBER", // separator-free spelling: CARD_NUMBER is not a substring of it
	"CVV",
	"CVC",
	"CCV",
	"PAN", // Primary Account Number

	// Crypto & Blockchain
	"MNEMONIC",
	"SEED",
	"RECOVERY",
	"WALLET",
	"PRIVATE_ADDRESS",

	// Database & Infrastructure
	"CONNECTION_STRING",
	"CONN_STRING",
	"DATABASE_URL",
	"DB_PASSWORD",
	"DSN",

	// Password/PII spellings not covered by PASSWORD above (SEC-006).
	"PWD",      // MYSQL_PWD, DB_PWD, PWD — distinct spelling: PASSWORD lacks PWD
	"USERNAME", // PII identifier, alongside SSN / CREDIT_CARD below

	// Compound spellings whose separators defeat substring matching.
	// ACCESS_KEY / CONNECTION_STRING / CARD_NUMBER only fire when the key
	// spells them contiguously; DB_PASS / PASS_WORD / ACCESSKEY / CONN_STR /
	// CONNSTRING previously leaked as plaintext through every masked channel.
	"PASS",       // word-anchored below: DB_PASS, SMTP_PASS — but not COMPASS
	"PASSCODE",   // TOTP/PIN keys; PASS would not anchor inside this run
	"ACCESSKEY",  // separator-free ACCESS_KEY
	"CONN_STR",   // abbreviated CONNECTION_STRING
	"CONNSTRING", // separator-free CONNECTION_STRING

	// Cloud & Services
	"AWS_SECRET",
	"AZURE_KEY",
	"GCP_KEY",
	"SERVICE_ACCOUNT",

	// HTTP auth header names: the content-scan layer had hand-maintained
	// "authorization=" spellings while IsKey did not classify the name, so
	// MaskValue("AUTHORIZATION", token) took the truncating branch.
	"AUTHORIZATION",
}

// wordAnchoredPatterns names patterns that IsKey matches only at identifier
// boundaries rather than as substrings (SEC-006). Short tokens like AUTH,
// PAN, PWD and PASS over-match ordinary words as substrings — AUTHOR/
// AUTHORITY, COMPANY/PANCAKE/EXPAND/JAPAN/SPANISH, MONKEY, COMPASS/BYPASS/
// SURPASS — turning benign keys into false "sensitive" hits that degrade
// audit-log readability. They stay in Patterns (AUTH, PAN, PWD, PASS) so
// SanitizeForLog keeps deriving their "key=" forms, where over-masking is
// the documented safe direction. USERNAME is word-anchored too: it lives in
// Patterns for the "username=" sanitize form, and a bare "USERNAME" still
// classifies as sensitive — it sits at identifier boundaries on both ends,
// so the anchored match fires (pinned by sensitive_test.go). The anchor only
// stops SUBSTRING over-matches such as "USERNAMES" or a longer embedded
// identifier run.
var wordAnchoredPatterns = []string{"AUTH", "PAN", "PWD", "USERNAME", "PASS"}

// wordAnchoredSet is the membership view of wordAnchoredPatterns, used to skip
// those patterns during IsKey's substring pass (they are re-checked at word
// boundaries afterward).
var wordAnchoredSet = func() map[string]bool {
	m := make(map[string]bool, len(wordAnchoredPatterns))
	for _, p := range wordAnchoredPatterns {
		m[p] = true
	}
	return m
}()

// Patterns are already uppercase, so IsKey uses them directly for
// case-insensitive matching without an additional ToUpper pass.

// sanitizeEqualsPatterns holds the lowercase "key=" forms used to detect and
// mask sensitive key=value pairs in logs and errors. It is DERIVED from
// Patterns so the two lists cannot drift: the hand-maintained copy was
// missing ENCRYPTION_KEY, SIGN_KEY, VERIFY_KEY, SOCIAL_SECURITY, CCV, PAN,
// PRIVATE_ADDRESS, CONN_STRING, AZURE_KEY, GCP_KEY and SERVICE_ACCOUNT, so
// "encryption_key=hunter2"-style pairs passed through SanitizeForLog
// unmasked. Over-masking from the mechanical derivation (e.g. "pan=" inside
// "japan=", "private=" on ordinary keys) follows the stated policy: masking
// is best-effort and erring toward [MASKED] is the safe direction.
var sanitizeEqualsPatterns = buildSanitizeEqualsPatterns()

func buildSanitizeEqualsPatterns() []string {
	out := make([]string, 0, 4*len(Patterns))
	for _, p := range Patterns {
		lower := strings.ToLower(p)
		out = append(out, lower+"=")
		// Separator spellings: the structured key space admits '-', '.' and
		// '@' where the .env convention uses '_', so "api-key=..." /
		// "api.key: ..." / "api@key=..." must mask like their underscore
		// forms (IsKey normalizes the same way). The colon and bare-key lists
		// derive from this one, so the variants propagate automatically.
		if strings.Contains(lower, "_") {
			out = append(out, strings.ReplaceAll(lower, "_", "-")+"=")
			out = append(out, strings.ReplaceAll(lower, "_", ".")+"=")
			out = append(out, strings.ReplaceAll(lower, "_", "@")+"=")
		}
	}
	return out
}

// sanitizePatterns extends sanitizeEqualsPatterns for SanitizeForLog with a
// colon-separated form of every entry (YAML and plain-text "password: ..."
// pairs — the '=' form alone left structured dumps unmasked) and the HTTP
// Authorization bearer scheme ("Bearer <token>"). Over-masking ordinary
// colon pairs (e.g. a config "seed: 42") is accepted: masking is
// best-effort and erring toward [MASKED] is the safe direction.
var sanitizePatterns = buildSanitizePatterns()

func buildSanitizePatterns() []string {
	patterns := make([]string, 0, 2*len(sanitizeEqualsPatterns)+1)
	patterns = append(patterns, sanitizeEqualsPatterns...)
	for _, p := range sanitizeEqualsPatterns {
		patterns = append(patterns, strings.TrimSuffix(p, "=")+":")
	}
	return append(patterns, "bearer ")
}

// sanitizeBareKeys holds the separator-free key forms ("password") so the
// scan can also mask "password : value" / "password = value" pairs. The
// contiguous "password="/'password:' patterns only match key and separator
// back to back, so whitespace-separated layouts — exactly the shape a
// rejected .env line has when it reaches the audit stream (the parser's
// no-separator path logs it verbatim) — previously passed through unmasked.
// A bare-key match masks only when the key is followed by [ \t]* and then
// '=' or ':', so prose that merely mentions a sensitive word stays visible.
var sanitizeBareKeys = buildSanitizeBareKeys()

func buildSanitizeBareKeys() []string {
	seen := make(map[string]struct{}, len(sanitizeEqualsPatterns))
	out := make([]string, 0, len(sanitizeEqualsPatterns))
	for _, p := range sanitizeEqualsPatterns {
		key := strings.TrimSuffix(p, "=")
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			out = append(out, key)
		}
	}
	return out
}

// IsKey determines if a key likely contains sensitive data.
// Uses byte-level comparison to avoid allocations from strings.ToUpper.
//
// SECURITY (SEC-006): short patterns in wordAnchoredPatterns (AUTH, PAN, PWD,
// USERNAME) are matched only at identifier boundaries, so ordinary words that
// embed them (AUTHOR, COMPANY, MONKEY, …) are no longer misclassified as
// sensitive; all other patterns still match as substrings. A trailing digit
// run closed by end-of-string or a separator (PASS1, AUTH2) counts as a
// boundary so legacy numbered spellings still classify.
func IsKey(key string) bool {
	if len(key) == 0 {
		return false
	}

	// Structured-format keys admit '-', '.' and '@' while Patterns are
	// '_'-compound, so classify the separator spellings through the underscore
	// one: api-key / api.key / api@key / public-key / credit-card detect
	// exactly like api_key / public_key / credit_card instead of slipping past
	// every compound pattern. '-' / '.' / '@' are not word bytes (see
	// isWordByte), so identifier-boundary matching is unaffected by the
	// rewrite; the one allocation applies only to keys that actually contain
	// one of the separators. Over-masking an ordinary dotted key that happens
	// to embed a sensitive compound (the stated best-effort policy) is the
	// safe direction.
	if strings.ContainsAny(key, "-.@") {
		b := []byte(key)
		for i, c := range b {
			if c == '-' || c == '.' || c == '@' {
				b[i] = '_'
			}
		}
		key = string(b)
	}

	// Check each pattern using zero-allocation case-insensitive matching.
	// Word-anchored patterns are skipped here and re-checked below at
	// identifier boundaries.
	for _, pattern := range Patterns {
		if !wordAnchoredSet[pattern] && containsIgnoreCase(key, pattern) {
			return true
		}
	}

	// Word-anchored patterns: match only when the pattern occupies an
	// identifier boundary (preceded and followed by a non-identifier byte).
	for _, pattern := range wordAnchoredPatterns {
		if containsWordIgnoreCase(key, pattern) {
			return true
		}
	}
	return false
}

// isWordByte reports whether c continues an identifier run, so a pattern is
// "word-anchored" when it is bounded on both sides by non-word bytes. '_' is
// deliberately NOT a word byte: env-var naming uses '_' as a separator, so
// DB_AUTH / MYSQL_PWD / PAN_NUMBER must still match (the pattern follows an
// underscore), while AUTHOR / MONKEY must not (the pattern is followed by a
// letter).
func isWordByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// containsWordIgnoreCase reports whether s contains pattern (case-insensitive,
// ASCII only) at an identifier boundary: neither the byte before the match nor
// the byte after it is an identifier byte. The boundary check makes AUTH match
// "AUTH_TOKEN" and "DB_AUTH" but not "AUTHOR"/"AUTHORITY", and PWD match
// "MYSQL_PWD" but not "PWD" inside an arbitrary run.
func containsWordIgnoreCase(s, pattern string) bool {
	patternLen := len(pattern)
	sLen := len(s)
	if patternLen > sLen || patternLen == 0 {
		return false
	}

	for i := 0; i <= sLen-patternLen; i++ {
		// Preceding byte must be an identifier boundary.
		if i > 0 && isWordByte(s[i-1]) {
			continue
		}
		// Following byte must be an identifier boundary. A trailing DIGIT run
		// closed by end-of-string or a separator also counts: PASS1 / PWD1 /
		// AUTH2 / USERNAME1 are classic legacy key spellings, and the plain
		// word-byte rule rejected them while separator forms (PWD_1) matched.
		// A digit run followed by another LETTER ("PASS1D") stays rejected.
		end := i + patternLen
		if end < sLen && isWordByte(s[end]) {
			if !endsWithDigitRun(s, end) {
				continue
			}
		}
		// Case-insensitive ASCII comparison over the window.
		match := true
		for j := 0; j < patternLen; j++ {
			c := s[i+j]
			if c >= 0x80 {
				match = false
				break
			}
			if c >= 'a' && c <= 'z' {
				c -= 32
			}
			if c != pattern[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// endsWithDigitRun reports whether s[off:] starts with a run of ASCII digits
// that extends to end-of-string or is closed by a non-identifier byte — the
// right-side boundary rule that lets word-anchored sensitive tokens match
// digit-suffixed spellings (PASS1, AUTH2).
func endsWithDigitRun(s string, off int) bool {
	i := off
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i >= len(s) || !isWordByte(s[i])
}

// containsIgnoreCase checks if s contains pattern (case-insensitive, ASCII only).
// Pattern must be uppercase. This function avoids any heap allocations for ASCII input.
// For non-ASCII input, falls back to strings.Contains + strings.ToUpper for correctness.
func containsIgnoreCase(s, pattern string) bool {
	patternLen := len(pattern)
	sLen := len(s)
	if patternLen > sLen || patternLen == 0 {
		return false
	}

	// ASCII-only fast path: slide window through s.
	// Non-ASCII detection is folded into the comparison loop to avoid a
	// separate O(n) pre-scan — for ASCII strings (the common case) this
	// halves the number of bytes examined.
	for i := 0; i <= sLen-patternLen; i++ {
		match := true
		for j := 0; j < patternLen; j++ {
			c := s[i+j]
			if c >= 0x80 {
				// Non-ASCII: fall back to Unicode-aware matching
				return strings.Contains(strings.ToUpper(s), pattern)
			}
			if c >= 'a' && c <= 'z' {
				c -= 32
			}
			if c != pattern[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// indexFoldASCII returns the byte offset of the first case-insensitive ASCII
// occurrence of pattern (which must be lowercase ASCII) in s at or after from,
// or -1 if there is none. Matching runs directly on s, so the returned index
// is always a valid index into the ORIGINAL string — unlike an index computed
// on a strings.ToLower copy, which can be misaligned when non-ASCII runes
// change length when lowercased. Non-ASCII bytes in s never match.
func indexFoldASCII(s, pattern string, from int) int {
	patternLen := len(pattern)
	if from < 0 {
		from = 0
	}
	for i := from; i+patternLen <= len(s); i++ {
		match := true
		for j := 0; j < patternLen; j++ {
			c := s[i+j]
			if c >= 0x80 {
				match = false
				break
			}
			if c >= 'A' && c <= 'Z' {
				c += 32
			}
			if c != pattern[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// maxValueDisplayLen is the maximum length of non-sensitive values displayed in logs.
const maxValueDisplayLen = 20

// MaskValue masks a value based on its sensitivity.
// This is a utility function for general value masking.
// Non-sensitive values run through SanitizeForLog, mirroring MaskInString's
// SEC-04 posture: truncation alone let "password=..." pairs pass unmasked.
//
// SECURITY (SEC-004): the sensitive branch previously rendered the exact
// length ("[MASKED:23 chars]") — a password-length oracle in logs and errors.
// It now renders the fixed "[MASKED]" form, matching SanitizeForLog, so the
// mask reveals neither the value nor its length.
func MaskValue(key, value string) string {
	if IsKey(key) {
		return "[MASKED]"
	}
	if len(value) <= maxValueDisplayLen {
		return SanitizeForLog(value)
	}
	// Back the cut off to a rune boundary: a raw byte-offset slice can split
	// a multi-byte rune and emit invalid UTF-8 from a sanitizer.
	cut := maxValueDisplayLen - 3
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return SanitizeForLog(value[:cut] + "...")
}

// MaskKey masks a key name for logging purposes.
func MaskKey(key string) string {
	return DefaultMaskKey(key)
}

// MaskInString masks potentially sensitive content in a string.
// Long strings are truncated to 50 characters, then key=value style secrets
// are masked via SanitizeForLog — truncation alone let "password=..." pairs
// through unmasked (SEC-04), leaving raw secrets in ValidationError.Value
// and ParseError.Content fields that Error() does not print but callers can
// still inspect via errors.As.
func MaskInString(s string) string {
	const maxLen = 50
	if len(s) > maxLen {
		// Rune-boundary backoff, same reason as MaskValue.
		cut := maxLen - 3
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "..."
	}
	return SanitizeForLog(s)
}

// SanitizeForLog removes potentially sensitive information from a string.
// It scans for patterns that might indicate sensitive data and masks them.
//
// Value boundaries (GEN-001: values containing spaces were previously cut
// at the first space, leaving "password=my secret phrase" mostly unmasked):
//   - a quoted value ("..." or '...') is masked through its closing quote,
//     so interior spaces and separators stay covered;
//   - an unquoted value is masked to the end of the line or to the start of
//     the NEXT key=value / key: pair (an identifier at a word boundary
//     followed by '=' or ':'), whichever comes first — separators inside
//     the value itself ("password=a=b") keep masking.
//
// SECURITY: Pattern matching operates directly on the original bytes via
// indexFoldASCII. It must NOT precompute strings.ToLower(s) and reuse those
// indices: ToLower can change the byte length of non-ASCII input (e.g. U+023A
// expands from 2 to 3 bytes when lowercased), so indices derived from the
// lowercased copy point into the wrong region of the original string — and
// when they run past len(s), the replacement is silently skipped and the
// secret passes through unmasked.
func SanitizeForLog(s string) string {
	if len(s) == 0 {
		return s
	}

	// Multi-pattern prefilter (multi_pattern.go): one DFA pass decides
	// whether ANY pattern can occur in s. When none can — the common case
	// for prose lines and ordinary values — both scan loops below are
	// provably no-ops and the masked output is exactly the sanitized input.
	// The DFA is an exact prefilter: false negatives would skip real
	// masking, so its equivalence to the indexFoldASCII scans is pinned by
	// TestACPatternPossibleMatchesBruteForce.
	if !acPatternPossible(s) {
		return removeControlChars(s)
	}

	// Find all replacements needed (pattern end position -> mask position)
	// Use a slice of structs to avoid map allocation for small number of matches
	type replacement struct {
		valueStart int // start of value to mask (after pattern)
		valueEnd   int // end of value to mask
	}
	var replacements []replacement

	// record appends the mask region for the value starting at valueStart
	// (already positioned past the key separator), if any value is present.
	record := func(valueStart int) {
		valueEnd := sanitizeValueEnd(s, valueStart)
		if valueEnd > valueStart {
			replacements = append(replacements, replacement{valueStart, valueEnd})
		}
	}

	// Find all pattern matches
	for _, pattern := range sanitizePatterns {
		patternLen := len(pattern)
		searchStart := 0

		for {
			idx := indexFoldASCII(s, pattern, searchStart)
			if idx == -1 {
				break
			}

			// Find the value after the pattern. Colon-separated (YAML)
			// forms allow horizontal whitespace between the colon and the
			// value; skip it so "password: hunter2" masks the same value
			// "password=hunter2" would.
			valueStart := idx + patternLen
			if pattern[patternLen-1] == ':' {
				for valueStart < len(s) && (s[valueStart] == ' ' || s[valueStart] == '\t') {
					valueStart++
				}
			}
			record(valueStart)

			// Continue searching after this match
			searchStart = valueStart + 1
			if searchStart >= len(s) {
				break
			}
		}
	}

	// Whitespace-separated key/separator layouts ("password : hunter2",
	// "secret = y"), plus digit/identifier-suffixed key spellings
	// ("password1=hunter2"): the contiguous patterns above cannot match
	// either shape, and the latter is exactly how rejected .env lines carry
	// secrets into the audit stream (the parser's no-separator path logs the
	// raw line). A bare-key match masks only when the token's identifier
	// continuation (if any) is followed by [ \t]* then '=' or ':', so prose
	// that merely mentions a sensitive word stays visible. Overlap with the
	// contiguous pass's regions is harmless: the application loop skips
	// replacements that start inside an already-masked region.
	for _, key := range sanitizeBareKeys {
		searchStart := 0

		for {
			idx := indexFoldASCII(s, key, searchStart)
			if idx == -1 {
				break
			}

			// Identifier continuation between token and separator: the
			// classification channel (IsKey) flags PASSWORD1 / API_KEY2 /
			// SECRET-1 as sensitive, but the old scan required the separator
			// to sit IMMEDIATELY after the token, so any intervening byte —
			// "password1=hunter2" — defeated the mask while the same key in
			// the audit stream was masked. Skipping [A-Za-z0-9_-] before the
			// whitespace/separator check closes the gap; a space or other
			// non-identifier byte stops the skip, so prose like "the password
			// used" still stays visible.
			valueStart := idx + len(key)
			for valueStart < len(s) && (isWordByte(s[valueStart]) || s[valueStart] == '-' || s[valueStart] == '_') {
				valueStart++
			}
			for valueStart < len(s) && (s[valueStart] == ' ' || s[valueStart] == '\t') {
				valueStart++
			}
			if valueStart >= len(s) || (s[valueStart] != '=' && s[valueStart] != ':') {
				if valueStart >= len(s) {
					break
				}
				searchStart = valueStart + 1
				continue
			}
			valueStart++ // past the separator
			// Mirror the contiguous colon forms: skip horizontal whitespace
			// between the separator and the value so the backward next-pair
			// scan inside sanitizeValueEnd sees the value's own start.
			for valueStart < len(s) && (s[valueStart] == ' ' || s[valueStart] == '\t') {
				valueStart++
			}
			record(valueStart)

			searchStart = valueStart + 1
			if searchStart >= len(s) {
				break
			}
		}
	}

	// If no replacements needed, just remove control characters
	if len(replacements) == 0 {
		return removeControlChars(s)
	}

	// Sort replacements by position (they may be out of order due to multiple patterns)
	sort.Slice(replacements, func(i, j int) bool {
		return replacements[i].valueStart < replacements[j].valueStart
	})

	// Build result with strings.Builder
	var result strings.Builder
	result.Grow(len(s))

	lastEnd := 0
	for _, r := range replacements {
		// Skip overlapping replacements
		if r.valueStart < lastEnd {
			continue
		}
		// Write unchanged portion
		result.WriteString(s[lastEnd:r.valueStart])
		// Write mask
		result.WriteString("[MASKED]")
		lastEnd = r.valueEnd
	}
	// Write remaining portion
	if lastEnd < len(s) {
		result.WriteString(s[lastEnd:])
	}

	return removeControlChars(result.String())
}

// sanitizeValueEnd returns the end of the masked region for the value that
// starts at valueStart (already positioned past the key separator).
//   - a quoted value ("..." or '...') is masked through its closing quote;
//   - an unquoted value is masked to the end of the line or to the start of
//     the NEXT key=value / key: pair, whichever comes first; an interior
//     separator with no such boundary ("password=a=b") keeps masking.
//
// Shared by the contiguous-pattern and bare-key scans of SanitizeForLog so
// the two passes cannot drift.
func sanitizeValueEnd(s string, valueStart int) int {
	valueEnd := valueStart
	if valueStart < len(s) && (s[valueStart] == '"' || s[valueStart] == '\'') {
		// Quoted value: mask through the matching closing quote. A
		// newline means the quote never closed — stop there and let
		// the fallback region stand (values do not span lines).
		quote := s[valueStart]
		valueEnd++
		for valueEnd < len(s) && s[valueEnd] != quote && s[valueEnd] != '\n' {
			valueEnd++
		}
		if valueEnd < len(s) && s[valueEnd] == quote {
			valueEnd++ // include the closing quote in the mask
		}
		return valueEnd
	}

	// Unquoted value: mask to the end of the line or to the
	// start of the next key=value / key: pair — an '=' or ':'
	// whose preceding identifier begins after whitespace. An
	// interior separator with no such boundary ("password=a=b")
	// stays part of the masked value.
	for valueEnd < len(s) {
		c := s[valueEnd]
		if c == '\n' {
			break
		}
		if c == '=' || c == ':' {
			k := valueEnd - 1
			for k >= valueStart && isMaskWordByte(s[k]) {
				k--
			}
			if k >= valueStart && (s[k] == ' ' || s[k] == '\t') {
				// The next pair starts at the identifier, so the
				// value ends before the whitespace gap in front
				// of it — the key itself must stay visible.
				valueEnd = k
				break
			}
		}
		valueEnd++
	}
	// The whitespace run before the next pair belongs to the
	// gap, not the secret.
	for valueEnd > valueStart && (s[valueEnd-1] == ' ' || s[valueEnd-1] == '\t') {
		valueEnd--
	}
	return valueEnd
}

// isMaskWordByte reports whether c can appear in an identifier that
// SanitizeForLog treats as the key of a following key=value pair.
func isMaskWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' ||
		c >= 'A' && c <= 'Z' ||
		c >= '0' && c <= '9' ||
		c == '_' || c == '-' || c == '.'
}

// Control-byte keep masks for stripControlChars: which bytes below 0x20 a
// sanitizer keeps. DEL (0x7F) is never kept — the prior pair of sanitizers
// disagreed on exactly that byte (the audit key sanitizer stripped it, the
// string-output sanitizer passed it through into error content), a real
// drift a single implementation prevents.
const (
	keepCtlLF  byte = 1 << iota
	keepCtlTab
	keepCtlCR
)

// stripControlChars removes the control bytes s carries beyond the keep
// mask — DEL (0x7F) is always removed — and reports whether anything was
// removed. maxOut bounds the emitted length (0 = uncapped), so a huge
// attacker-chosen string cannot be copied whole just to be truncated
// downstream. Shared by the string-output sanitizer (removeControlChars,
// feeding error content) and the audit trail's key sanitizer
// (SanitizeKeyForLog) so their byte policies cannot drift again. The
// validator-side control-byte checks (internal/validator.go's value table,
// path_validator.go's path check) deliberately do NOT share this scanner:
// they REJECT input on different policies on the hot validation path
// instead of sanitizing output.
func stripControlChars(s string, keep byte, maxOut int) (string, bool) {
	hasControl := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == 0x7F {
			hasControl = true
			break
		}
		if c < 0x20 {
			switch c {
			case '\n':
				if keep&keepCtlLF != 0 {
					continue
				}
			case '\t':
				if keep&keepCtlTab != 0 {
					continue
				}
			case '\r':
				if keep&keepCtlCR != 0 {
					continue
				}
			}
			hasControl = true
			break
		}
	}
	if !hasControl {
		// Over-length input is "changed" too even with no control byte: the
		// audit key sanitizer caps attacker-chosen keys unconditionally, so
		// maxOut must truncate here as well, not only on the strip path.
		if maxOut > 0 && len(s) > maxOut {
			return s[:maxOut], true
		}
		return s, false
	}

	growHint := len(s)
	if maxOut > 0 && growHint > maxOut {
		growHint = maxOut
	}
	var b strings.Builder
	b.Grow(growHint)
	for i := 0; i < len(s); i++ {
		if maxOut > 0 && b.Len() >= maxOut {
			break
		}
		c := s[i]
		if c == 0x7F {
			continue
		}
		if c < 0x20 {
			switch c {
			case '\n':
				if keep&keepCtlLF != 0 {
					b.WriteByte(c)
				}
			case '\t':
				if keep&keepCtlTab != 0 {
					b.WriteByte(c)
				}
			case '\r':
				if keep&keepCtlCR != 0 {
					b.WriteByte(c)
				}
			}
			continue
		}
		b.WriteByte(c)
	}
	return b.String(), true
}

// removeControlChars removes control characters except newline and tab.
// DEL (0x7F) is removed too: the error-content surfaces this feeds
// (ParseError.Content, ValidationError.Value) must not pass through the
// byte the audit trail's key sanitizer strips — the old keep was the drift
// that made one sanitizer's output unsafe where the other's was clean.
func removeControlChars(s string) string {
	cleaned, _ := stripControlChars(s, keepCtlLF|keepCtlTab, 0)
	return cleaned
}
