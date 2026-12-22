package internal

import "testing"

// TestACPatternPossibleMatchesBruteForce pins the prefilter's exactness
// against a brute-force reference: acPatternPossible must answer true
// exactly when indexFoldASCII would find at least one occurrence of any
// sanitizePatterns / sanitizeBareKeys entry — the property the
// SanitizeForLog fast path relies on (a false skip would leave secrets
// unmasked).
func TestACPatternPossibleMatchesBruteForce(t *testing.T) {
	corpus := []string{
		"",
		"see the documentation for details",
		"The quick brown fox jumps over the lazy dog",
		"password=hunter2",
		"PASSWORD: secret",
		"DB_PASSWORD='p@ss w0rd'",
		"api-key=abc123",
		"api.key: value",
		"api@key=x",
		"password1=hunter2",
		"the password used here is hunter2",
		"secret = y",
		"password : value",
		"Authorization: Bearer abc.def.ghi",
		"authorization=bearer token",
		"Bearish market sentiment",
		"pan",
		"PANCAKE recipe",
		"japan=trip",
		"AUTH=1",
		"AUTHOR=orm",
		"PASS1=legacy",
		"PWD",
		"USERNAME=admin",
		"usernames are visible",
		"Mixed CASE: TOKEN=abc",
		"token=abc",
		"Bearer ",
		"bearer tokens expire",
		"seed: 42",
		"SEED=0xdeadbeef",
		"conn_str=x",
		"CONNSTRING",
		"cardnumber=4111",
		"CREDIT_CARD",
		"credit-card=4111-1111",
		"service_account=sa@project",
		"AWS_SECRET_KEY=...",
		"localhost:8080",
		"12:30",
		"https://example.com/path?q=1",
		"KEY=value",
		"VAR_1=hello world",
		"\u00dc=password",             // non-ASCII before a real pattern
		"p\u00dcassword=nothing",      // non-ASCII breaks the pattern itself
		"passw\u00f6rd=x",             // pattern interrupted by non-ASCII
		"password=\u00fcnicode value", // pattern with non-ASCII value
		"\u5bc6\u7801=password123",    // CJK prose carrying a real pair
		"password\u2081=hunter2",      // unicode subscript after key
		"pass word = split",           // spaced key: bare-key layout
		"password =- leading",
		"xpassword=embedded", // substring hit inside a longer word
		"tokens",
		"__password__=x",
		"password\nsecond line",
	}
	for _, s := range corpus {
		want := bruteForceAnyPattern(s)
		if got := acPatternPossible(s); got != want {
			t.Errorf("acPatternPossible(%q) = %v, want %v", s, got, want)
		}
	}
}

// bruteForceAnyPattern is the reference the prefilter must agree with: the
// plain any-pattern-exists check the two SanitizeForLog loops perform.
func bruteForceAnyPattern(s string) bool {
	for _, p := range sanitizePatterns {
		if indexFoldASCII(s, p, 0) != -1 {
			return true
		}
	}
	for _, k := range sanitizeBareKeys {
		if indexFoldASCII(s, k, 0) != -1 {
			return true
		}
	}
	return false
}

// TestACAutomatonExhaustive drives every registered pattern through the
// DFA with one surrounding character on each side — each pattern must be
// found (no false skips), in both cases.
func TestACAutomatonExhaustive(t *testing.T) {
	check := func(p string) {
		t.Helper()
		for _, variant := range []string{"x" + p + "y", p, "X" + p + "Y"} {
			if !acPatternPossible(variant) {
				t.Errorf("acPatternPossible(%q) = false for pattern %q", variant, p)
			}
		}
	}
	for _, p := range sanitizePatterns {
		check(p)
	}
	for _, k := range sanitizeBareKeys {
		check(k)
	}
}
