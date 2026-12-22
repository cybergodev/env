package internal

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestIsKey(t *testing.T) {
	tests := []struct {
		key      string
		expected bool
	}{
		// Boundary: the empty key is never sensitive.
		{"", false},

		// Sensitive keys
		{"PASSWORD", true},
		{"password", true},
		{"DB_PASSWORD", true},
		{"API_KEY", true},
		{"SECRET_TOKEN", true},
		{"PRIVATE_KEY", true},
		{"ACCESS_KEY", true},
		{"SECRET_KEY", true},
		{"CREDENTIAL", true},
		{"AUTH_TOKEN", true},
		{"SESSION_ID", true},
		{"COOKIE_SECRET", true},
		{"PASSPHRASE", true},

		// PIN: AUTHORIZATION classifies as a key, not only as a sanitize
		// "authorization=" form — previously MaskValue("AUTHORIZATION",
		// token) took the truncating branch while TOKEN got [MASKED].
		{"AUTHORIZATION", true},
		{"PROXY_AUTHORIZATION", true},

		// SECURITY: DATABASE_URL is now considered sensitive because
		// it typically contains credentials (e.g., postgresql://user:password@host/db)
		{"DATABASE_URL", true},
		{"CONNECTION_STRING", true},

		// Non-ASCII boundaries: containsIgnoreCase must fall back to its
		// Unicode-aware path (a window byte >= 0x80) and stay correct both
		// when the pattern misses ("PÄSSWORD" is not PASSWORD) and when it
		// hits after the non-ASCII byte.
		{"PÄSSWORD", false},
		{"Ω_API_KEY", true},
		// containsWordIgnoreCase hits the same >= 0x80 window break and
		// must not match PAN through the Ä.
		{"PÄN", false},

		// Non-sensitive keys
		{"HOSTNAME", false},
		{"PORT", false},
		{"DEBUG", false},
		{"LOG_LEVEL", false},
		{"SERVER_NAME", false},
		{"TIMEOUT", false},

		// SEC-006 word-anchoring: ordinary words that embed the short patterns
		// AUTH / PAN / PWD must NOT be misclassified as sensitive.
		{"AUTHOR", false},
		{"AUTHORITY", false},
		{"COMPANY", false},
		{"PANCAKE", false},
		{"EXPAND", false},
		{"JAPAN", false},
		{"SPANISH", false},
		{"MONKEY", false},
		{"KEYBOARD", false},

		// SEC-006 word-anchoring: the same short patterns still match at
		// identifier boundaries (surrounded by '_' or end-of-key).
		{"DB_AUTH", true},
		{"MYSQL_PWD", true},
		{"DB_PWD", true},
		{"PWD", true},
		{"PAN_NUMBER", true},
		{"AUTH", true},

		// SEC-006 additions: password/PII spellings PASSWORD lacked.
		{"USERNAME", true},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			result := IsKey(tt.key)
			if result != tt.expected {
				t.Errorf("IsKey(%q) = %v, want %v", tt.key, result, tt.expected)
			}
		})
	}
}

func TestMaskValue(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		value      string
		contains   string
		notContain string
	}{
		{
			name:       "sensitive value masked",
			key:        "PASSWORD",
			value:      "secret123",
			contains:   "MASKED",
			notContain: "secret123",
		},
		{
			name:       "short non-sensitive value unchanged",
			key:        "PORT",
			value:      "8080",
			contains:   "8080",
			notContain: "",
		},
		{
			name:       "long non-sensitive value truncated",
			key:        "HOSTNAME",
			value:      "verylonghostnamethatneedstobetruncated.example.com",
			contains:   "...",
			notContain: "example.com",
		},
		{
			// SEC-04 parity with MaskInString: truncation alone let
			// key=value secrets through unmasked in non-sensitive values.
			name:       "non-sensitive value with embedded secret sanitized",
			key:        "NOTE",
			value:      "note password=hunter2 and more",
			contains:   "note",
			notContain: "hunter2",
		},
		{
			name:       "short non-sensitive value with token pattern sanitized",
			key:        "COMMENT",
			value:      "token=abc123",
			contains:   "[MASKED]",
			notContain: "abc123",
		},
		{
			// SEC-04 follow-up: a secret carried INSIDE a value under a
			// non-sensitive key name still gets its exposed prefix scrubbed
			// via the pwd= pattern.
			name:       "non-sensitive value with connection-string password sanitized",
			key:        "DB_CONN",
			value:      "Server=db;Pwd=hunter2;Extra=1",
			contains:   "[MASKED]",
			notContain: "hunter2",
		},
		{
			// PIN: an Authorization header value masks in full instead of
			// exposing the bearer token's first ~17 characters through the
			// truncating branch.
			name:       "authorization header value fully masked",
			key:        "AUTHORIZATION",
			value:      "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
			contains:   "MASKED",
			notContain: "eyJhbGciOiJIUzI1NiIs",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := MaskValue(tt.key, tt.value)
			if !strings.Contains(result, tt.contains) {
				t.Errorf("MaskValue() = %q, want to contain %q", result, tt.contains)
			}
			if tt.notContain != "" && strings.Contains(result, tt.notContain) {
				t.Errorf("MaskValue() = %q, should not contain %q", result, tt.notContain)
			}
		})
	}
}

func TestMaskKey(t *testing.T) {
	// Every input masks to the same constant; one typical key and the empty
	// key cover the contract.
	tests := []struct {
		key      string
		expected string
	}{
		{"API_KEY", "[MASKED]"},
		{"", "[MASKED]"},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			result := MaskKey(tt.key)
			if result != tt.expected {
				t.Errorf("MaskKey(%q) = %q, want %q", tt.key, result, tt.expected)
			}
		})
	}
}

func TestPatternsList(t *testing.T) {
	// PIN: the derived equals-form list carries no duplicate entries — a
	// hand-appended extra that Patterns already derives (the former pwd=)
	// made every SanitizeForLog call scan and record the same region twice.
	seen := make(map[string]bool, len(sanitizeEqualsPatterns))
	for _, p := range sanitizeEqualsPatterns {
		if seen[p] {
			t.Errorf("sanitizeEqualsPatterns contains duplicate %q", p)
		}
		seen[p] = true
	}
}

// TestSanitizeForLog_Forms pins the masked-region grammar in one suite,
// one subtest per behavior class:
//
//   - non-ASCII alignment: pattern indices stay aligned with the original
//     string when a character's lowercased form has a different byte length
//     (U+023A grows, U+0130 shrinks — matching on a ToLower copy previously
//     shifted indices past len(s) and leaked the secret);
//   - colon/bearer forms (GEN-001): colon-separated pairs, the
//     authorization=/pwd= equals forms, and "Bearer <token>" mask with the
//     same key list as the shell-style form; colon forms skip horizontal
//     whitespace before the value;
//   - multi-word values (GEN-001 value-boundary fix): a secret containing
//     spaces masks in full, quoted values mask through the closing quote,
//     and the next key=value pair still starts a new region;
//   - whitespace-separated forms: "key : value" / "key = value" layouts —
//     exactly the shape a rejected .env line carries — mask too; prose that
//     merely mentions a sensitive word stays visible;
//   - hyphenated keys: the structured key space admits '-' while Patterns
//     are '_'-compound, so api-key / credit-card mask like their underscore
//     spellings.
func TestSanitizeForLog_Forms(t *testing.T) {
	t.Run("non-ASCII index alignment", func(t *testing.T) {
		// U+023A (LATIN CAPITAL LETTER A WITH STROKE) grows under ToLower.
		expand := strings.Repeat("Ⱥ", 20) + "password=supersecret tail"
		if out := SanitizeForLog(expand); strings.Contains(out, "supersecret") {
			t.Errorf("SanitizeForLog() leaked secret with length-expanding runes: %q", out)
		}

		// U+0130 (LATIN CAPITAL LETTER I WITH DOT ABOVE) shrinks under ToLower.
		shrink := strings.Repeat("İ", 20) + "token=abc123xyz more"
		if out := SanitizeForLog(shrink); strings.Contains(out, "abc123xyz") {
			t.Errorf("SanitizeForLog() leaked secret with length-shrinking runes: %q", out)
		}

		// Pure ASCII behavior is unchanged.
		if out := SanitizeForLog("user=bob Password=hunter2"); !strings.Contains(out, "[MASKED]") || strings.Contains(out, "hunter2") {
			t.Errorf("SanitizeForLog() = %q, want masked password", out)
		}
	})

	t.Run("colon, equals and bearer forms", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
			want  string
		}{
			{"yaml pair with space", "db:\n  password: hunter2\n", "db:\n  password: [MASKED]\n"},
			{"yaml pair indented with tab", "password:\thunter2", "password:\t[MASKED]"},
			{"compact colon pair", "token:abc123", "token:[MASKED]"},
			{"api key colon form", "api_key: sk-1234567890", "api_key: [MASKED]"},
			{"authorization equals form masks scheme", "authorization=Bearer", "authorization=[MASKED]"},
			// PIN: the "=" forms are DERIVED from Patterns — these spellings
			// had no entry in the former hand-maintained list and leaked
			// verbatim (folded from the former notContains-style test).
			{"password equals form", "password=secret123", "password=[MASKED]"},
			{"token equals form", "token=abc123xyz", "token=[MASKED]"},
			{"api_key equals form", "api_key=mysecretkey", "api_key=[MASKED]"},
			{"encryption_key equals form", "encryption_key=hunter2", "encryption_key=[MASKED]"},
			{"sign_key equals form", "sign_key=abcd1234", "sign_key=[MASKED]"},
			{"conn_string equals form masks remainder", "conn_string=Server=db;Pwd=hunter2", "conn_string=[MASKED]"},
			{"service_account equals form", "service_account=svc-prod-9f2", "service_account=[MASKED]"},
			{"encryption_key colon form", "encryption_key: hunter2", "encryption_key: [MASKED]"},
			{"pwd in connection string", "Server=db;Pwd=hunter2", "Server=db;Pwd=[MASKED]"},
			// The value-boundary extension masks the whole remainder as one
			// region — "Bearer" and the token alike — instead of two adjacent
			// masks split at the space.
			{"bearer scheme masks the token", "Authorization: Bearer eyJhbGciOi", "Authorization: [MASKED]"},
			{"non-sensitive colon pairs untouched", "host: localhost:5432", "host: localhost:5432"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if got := SanitizeForLog(tt.input); got != tt.want {
					t.Errorf("SanitizeForLog(%q) = %q, want %q", tt.input, got, tt.want)
				}
			})
		}
	})

	t.Run("multi-word and quoted values", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
			want  string
		}{
			{"unquoted multi-word secret fully masked",
				"password=my secret phrase", "password=[MASKED]"},
			{"double-quoted value masks through closing quote",
				`password="my secret phrase"`, "password=[MASKED]"},
			{"single-quoted value masks through closing quote",
				"password='two words'", "password=[MASKED]"},
			{"next pair starts a new region",
				"password=my secret token=abc", "password=[MASKED] token=[MASKED]"},
			{"colon pair after multi-word value",
				"password=my secret host: localhost", "password=[MASKED] host: localhost"},
			{"interior equals stay inside the mask",
				"password=a=b", "password=[MASKED]"},
			{"url with colon inside value stays masked",
				"secret=http://example.com path", "secret=[MASKED]"},
			{"yaml colon form with multi-word value",
				"apikey: three word key", "apikey: [MASKED]"},
			{"unterminated quote masks to end of line",
				"password='never closed\nnext line", "password=[MASKED]\nnext line"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if got := SanitizeForLog(tt.input); got != tt.want {
					t.Errorf("SanitizeForLog(%q) = %q, want %q", tt.input, got, tt.want)
				}
			})
		}
	})

	t.Run("whitespace-separated forms", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
			want  string
		}{
			{"colon with spaces", "password : hunter2", "password : [MASKED]"},
			{"equals with spaces", "password = hunter2", "password = [MASKED]"},
			{"tab separated", "token\t=\tabc123", "token\t=\t[MASKED]"},
			{"rejected env line prefix", "no separator, line skipped: password : hunter2",
				"no separator, line skipped: password : [MASKED]"},
			{"multi-word value", "password : my secret phrase", "password : [MASKED]"},
			{"quoted value", "password : 'abc def'", "password : [MASKED]"},
			{"next pair boundary", "password : a=b", "password : [MASKED]"},
			{"preserves following line", "password : hunter2\nnext: value", "password : [MASKED]\nnext: value"},
			{"prose without separator untouched", "the password is strong", "the password is strong"},
			{"non-sensitive key untouched", "host : localhost", "host : localhost"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if got := SanitizeForLog(tt.input); got != tt.want {
					t.Errorf("SanitizeForLog(%q) = %q, want %q", tt.input, got, tt.want)
				}
			})
		}
	})

	t.Run("hyphenated keys", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
			want  string
		}{
			{"hyphen equals form", "api-key=sk-1234567890", "api-key=[MASKED]"},
			{"hyphen colon form", "public-key: MIIBIjANBg", "public-key: [MASKED]"},
			{"hyphen colon with space", "credit-card : 4111 1111 1111 1111", "credit-card : [MASKED]"},
			{"underscore forms unchanged", "api_key=sk-1234567890", "api_key=[MASKED]"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if got := SanitizeForLog(tt.input); got != tt.want {
					t.Errorf("SanitizeForLog(%q) = %q, want %q", tt.input, got, tt.want)
				}
			})
		}
	})

	t.Run("control characters stripped", func(t *testing.T) {
		// Exact output not pinned — the strip is positional; the contract is
		// that NUL/control bytes never survive into a log line.
		if out := SanitizeForLog("value\x00with\x01nulls"); strings.Contains(out, "\x00") {
			t.Errorf("SanitizeForLog() = %q, should not contain control bytes", out)
		}
	})
}

// TestMaskingTruncationRespectsRuneBoundaries pins the multi-byte truncation
// backoff in both maskers: the cut never splits a UTF-8 rune, so the masked
// output stays valid UTF-8 with the "..." suffix.
func TestMaskingTruncationRespectsRuneBoundaries(t *testing.T) {
	longMultibyte := strings.Repeat("密", 30) // 90 bytes > maxValueDisplayLen (20)
	got := MaskValue("PLAIN_KEY", longMultibyte)
	if !utf8.ValidString(got) {
		t.Errorf("MaskValue() emitted invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("MaskValue() = %q, want a truncated ...-suffixed value", got)
	}

	line := "password=" + longMultibyte
	got = MaskInString(line)
	if !utf8.ValidString(got) {
		t.Errorf("MaskInString() emitted invalid UTF-8: %q", got)
	}
}

// TestStripControlChars_Policies pins the shared sanitizer byte policies and
// the semantics the audit key sanitizer depends on: DEL stripped everywhere,
// per-caller keeps, and unconditional over-length truncation even with no
// control bytes (the cap is not only a strip-path side effect).
func TestStripControlChars_Policies(t *testing.T) {
	t.Run("string-output sanitizer keeps LF and TAB, strips DEL and CR", func(t *testing.T) {
		got, changed := stripControlChars("a\x7Fb\nc\td\re", keepCtlLF|keepCtlTab, 0)
		if got != "ab\nc\tde" || !changed {
			t.Errorf("got %q (changed=%v), want %q", got, changed, "ab\nc\tde")
		}
	})
	t.Run("audit key sanitizer strips all controls and caps length", func(t *testing.T) {
		got, _ := stripControlChars(strings.Repeat("ab", 1024), 0, maxAuditKeyLength)
		if len(got) != maxAuditKeyLength {
			t.Errorf("len = %d, want capped at %d", len(got), maxAuditKeyLength)
		}
		clean := strings.Repeat("x", maxAuditKeyLength+10)
		got2, changed := stripControlChars(clean, 0, maxAuditKeyLength)
		if got2 != clean[:maxAuditKeyLength] || !changed {
			t.Errorf("clean over-length input not truncated: len=%d changed=%v", len(got2), changed)
		}
	})
	t.Run("removeControlChars no longer passes DEL through", func(t *testing.T) {
		if got := removeControlChars("a\x7Fb"); got != "ab" {
			t.Errorf("removeControlChars kept DEL: %q", got)
		}
	})
}
