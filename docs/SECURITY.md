# Security Policy

[![Security](https://img.shields.io/badge/Security-Hardened-green.svg)]()
[![Audit](https://img.shields.io/badge/Audit-Enabled-blue.svg)]()

## Reporting a Vulnerability

**Do NOT report security vulnerabilities through public GitHub issues.**

Instead, please report them via:

- **Email**: cybergodev@gmail.com
- **GitHub Security Advisory**: [Report a vulnerability](https://github.com/cybergodev/env/security/advisories/new)

## Supported Versions

Only the latest tagged release receives security patches. Consumers should
pin a tagged version (`go get github.com/cybergodev/env@vX.Y.Z`) rather than
a pseudo-version.

| Version | Supported |
|---------|-----------|
| latest tag on `main` | ✅ |
| older tags | ❌ (upgrade) |

## Response & Disclosure Timeline

| Stage | Target |
|-------|--------|
| Acknowledgement | within 5 business days |
| Triage & severity assignment | within 10 business days |
| Fix & coordinated release | within 30 days for High/Critical; next release otherwise |
| Public disclosure | after the fix ships, credit to the reporter unless anonymity is requested |

The library has **zero third-party dependencies** (stdlib only, verified by
`go.mod`), so the third-party CVE surface is empty; stdlib exposure is
tracked by CI (govulncheck).

---

## Security Features

This library is designed for **high-security environments** with the following built-in protections:

### Input Validation

| Protection | Description |
|------------|-------------|
| **Key Pattern Validation** | `.env` parsing allows only `^[A-Za-z][A-Za-z0-9_]*$` by default; `Loader.Set()` accepts the wider structured-format key space (letters, digits, `_`, `@`, `-`, `.` — dotted keys are settable; pure-digit keys are rejected as ambiguous with array indices) unless a custom `KeyPattern` is configured. A custom `KeyPattern` applies to **every** format (`.env`, JSON, YAML) and `Set` — a namespace restriction cannot be bypassed by renaming a file's extension. Custom patterns must be anchored (`^...$`); construction rejects unanchored ones because an unanchored regexp matches substrings and would admit keys full of arbitrary characters |
| **Value Content Validation** | Blocks null bytes and control characters (tab, newline, and carriage return are permitted) |
| **Key Length Limits** | Default: 128 chars, Hard limit: 1024 chars |
| **Value Length Limits** | Default: 8192 chars, Hard limit: 1MB |

### File Security

| Protection | Description |
|------------|-------------|
| **File Size Limits** | Default: 8MB, Hard limit: 100MB |
| **Line Length Limits** | Default: 8192 chars, Hard limit: 64KB |
| **Variable Count Limits** | Default: 1000, Hard limit: 10,000 |
| **Nesting Depth Limits (JSON/YAML)** | Default: 16 levels, Hard limit: 100 levels |
| **Parse-Aggregate Hard Caps (SEC-02, CWE-400)** | Hard limits on YAML tokens (200,000) and JSON nodes (200,000): a size-legal file of tiny lines/objects is stopped mid-parse instead of amplifying the input ~50× in memory before the variable-count check runs |
| **Format Detection** | Automatic detection by extension |

### Forbidden Keys

The following system-critical keys are blocked by default:

```
# Dynamic linker / library preloading (Unix)
PATH, LD_PRELOAD, LD_PRELOAD_32, LD_PRELOAD_64,
LD_LIBRARY_PATH, LD_LIBRARY_PATH_32, LD_LIBRARY_PATH_64,
LD_DEBUG, LD_AUDIT, DYLD_INSERT_LIBRARIES, DYLD_LIBRARY_PATH,
DYLD_FALLBACK_LIBRARY_PATH, DYLD_FRAMEWORK_PATH
# Shell escape
IFS, SHELL, ENV, BASH_ENV, ZDOTDIR
# Language-specific injection
PERL5OPT, PERL5LIB, PERL5DB, PYTHONPATH, PYTHONHOME, PYTHONSTARTUP, PYTHONINSPECT,
RUBYLIB, RUBYOPT, GEM_PATH, GEM_HOME, NODE_PATH, NODE_OPTIONS
# Runtime/VM code-execution option vectors
RUSTFLAGS, JAVA_TOOL_OPTIONS, JDK_JAVA_OPTIONS, _JAVA_OPTIONS,
CLASSPATH, PS4, SHELLOPTS, BASHOPTS
# Git config/proxy injection
GIT_CONFIG_COUNT, GIT_PROXY_COMMAND,
GIT_SSH, GIT_SSH_COMMAND, GIT_CONFIG_PARAMETERS,
GIT_CONFIG_GLOBAL, GIT_CONFIG_SYSTEM, GIT_ALLOW_PROTOCOL
# Windows-specific injection
COMSPEC, PATHEXT, SYSTEMROOT, WINDIR
```

> Custom forbidden keys can be added via `cfg.ForbiddenKeys`; they are merged
> with the defaults above (the defaults cannot be removed).

### Memory Security

| Feature | Description |
|---------|-------------|
| **SecureValue** | The value's internal byte slice is zeroed — including unused slice capacity — on Close/Release and by a finalizer |
| **Memory locking** | Optional (`SetMemoryLockEnabled`): mlock on Linux/macOS, VirtualLock on Windows |
| **Sensitive Data Masking** | Logs and errors never expose values; sensitive keys are masked |
| **Memory Pool Clearing** | Pooled objects are cleared before reuse |
| **Finalizer Cleanup** | GC triggers secure erasure of the internal byte slice |

**Protection scope — what memory locking does NOT cover (GEN-001 disclosure).**
The lock and zeroing protect only the `SecureValue`'s internal `[]byte`:

- Every read API that surfaces values as Go strings — `Reveal` on a
  SecureValue, the plain lookup family (`Lookup`, `GetString` and the other
  typed getters), `All` (the public snapshot of a loader's values; internally
  `ToMap`), `GetSecure` (which copies through an intermediate string), and
  `Apply` — produces an immutable string copy that is
  neither locked nor zeroed; it survives until the GC reclaims it, and the
  GC does not erase memory. Minimize reads, and prefer `Bytes()` (a copy
  you can wipe yourself with `ClearBytes`) or short-lived scopes.
- Memory locking exists on Linux, macOS and Windows only. On other
  platforms (BSD, Solaris, AIX, Plan9, WASM) `LockMemory` returns
  `ErrMemoryLockNotSupported` and, outside strict mode, the failure is
  silent: values are usable and unlocked. Check `IsMemoryLocked()` on the
  value, or `IsMemoryLockSupported()` for platform support, if locking is a
  requirement. In strict mode a lock failure returns an error alongside a
  USABLE value — the error signals "not locked", it does not withhold the
  secret; callers who need the lock as a hard requirement must treat the
  error as fatal themselves instead of relying on the library to refuse
  creation.
- A window of unlocked memory exists between value creation and the lock
  call, and between unlock and zeroing on reset.
- mlock/VirtualLock operate at PAGE granularity: a small secret shares the
  locked page with unrelated same-size-class allocations, and unlock/zeroing
  of one value can affect the page another value reports as locked —
  `IsMemoryLocked()` can therefore over-report protection for small values.
  Treat the lock as a defense-in-depth layer, not a guarantee for
  page-straddling allocations.
- mlock/VirtualLock do NOT prevent hibernation files or crash dumps from
  writing the memory to disk. On Unix, mlock requires the process's
  locked-memory limit (`ulimit -l` / `CAP_IPC_LOCK`) to be raised for large
  working sets; on Windows, VirtualLock needs no special privilege but is
  bounded by the process's minimum working-set size.
- Values that pass through variable expansion transit pooled buffers and
  `strings.Builder` scratch that cannot be zeroed; only their pool slots
  are cleared for reuse.
- `Release()` returns the zeroed SecureValue object to an internal pool for
  reuse. A pointer retained past its `Release` can be handed to a later
  `NewSecureValue`/`GetSecure` and re-initialized with a DIFFERENT secret —
  reads through the stale pointer then return that other value. Use
  `Close()` instead of `Release()` whenever a pointer's lifetime cannot be
  guaranteed (it zeroes without pooling); never share a SecureValue pointer
  beyond the scope that owns its release.

**Masking side channel.** `SecureValue.Masked()` embeds a length —
`[SECURE:<N> bytes]`, plus a lock-status suffix (` locked`, ` lock-failed` or
` unlocked`) when memory locking is enabled — which leaks the length (and
rotation) of the secret to anyone who can read the logs. Key masks and value
masks are fixed tokens (`[MASKED]`) that reveal neither content nor length,
per SEC-005. This is a deliberate debugging affordance; treat masked logs
accordingly when the length of a SecureValue is itself sensitive.

### Variable Expansion Security

| Protection | Description |
|------------|-------------|
| **Depth Limiting** | Default: 5 levels, Hard limit: 20 levels |
| **Cycle Detection** | Prevents infinite expansion loops |
| **Key Validation** | Only valid keys are expanded |
| **Write-back Policy** | A `${VAR:=default}` write-back materializes a NEW key — materialized keys re-run the full key rule (length, pattern, allowed/forbidden policy), so a write-back cannot smuggle a policy key past the per-line validation |
| **Output Length Bound** | Expanded values are bounded mid-build (peak memory is O(depth × max value length), not exponential) |
| **Loader Boundary** | Every loaded key set re-runs the allowed/forbidden policy at the loader, including keys returned by registered custom parsers. Note the boundary's scope: it is a POLICY check only — shape and length rules (key pattern, MaxKeyLength) are enforced by the parsers and by `Set`, not re-run here; a `ForceRegisterParser` override that returns malformed keys owns their validation (documented ownership transfer) |

### Expansion Scope

By default, `${VAR}` references resolve from the loaded file only
(`ExpansionFileOnly`). The process-environment fallback is **opt-in** and must
be requested explicitly — a configuration file otherwise cannot capture
unrelated process secrets (e.g. `${AWS_SECRET_ACCESS_KEY}`) into its values.

When configuration files come from a fully trusted source, restore the
traditional dotenv semantics by opting back into the process fallback:

```go
cfg := env.DefaultConfig()
cfg.ExpansionScope = env.ExpansionFileThenProcess
```

With the default `ExpansionFileOnly`, references that are not defined in the
file(s) being loaded expand to the empty string instead of reading
`os.Environ`.

### Concurrency Safety

- All operations are **thread-safe**
- Sharded storage design (32 shards) for reduced lock contention
- Atomic operations for fast-path checks
- Full test suite passes under the race detector (`go test -race ./...`)

---

## Configuration

### Production-Ready Configuration

```go
cfg := env.ProductionConfig()
cfg.Filenames = []string{"app.env"}  // relative paths only; absolute paths are rejected
cfg.AuditEnabled = true
cfg.AuditHandler = env.NewJSONAuditHandler(auditFile)
cfg.RequiredKeys = []string{"DATABASE_URL", "API_KEY"}
```

> **Path Restriction**: For security, file paths must be relative — absolute
> paths (`/etc/app/.env`, `C:\app\.env`), UNC paths (`\\server\share`),
> URL-encoded paths (`%2e%2e`), and path traversal (`../`) are all rejected.
> Use a working directory or symlink strategy to point at files outside the
> current directory.

> **Warning**: Do NOT use `os.Stdout` with `JSONAuditHandler` in production.
> The handler's `Close()` method will close the underlying writer, which would
> close stdout. Use a file or custom writer instead. For testing, use
> `NewNopAuditHandler()` to avoid this issue.

### Security Settings

```go
cfg := env.DefaultConfig()

// Key validation
cfg.KeyPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)
cfg.ValidateValues = true

// Key restrictions
cfg.AllowedKeys = []string{"APP_PORT", "APP_HOST"}
cfg.ForbiddenKeys = []string{"PATH", "HOME"}

// Limits
cfg.MaxFileSize = 64 * 1024      // 64KB
cfg.MaxVariables = 50
cfg.MaxKeyLength = 32
cfg.MaxValueLength = 1024
```

---

## Secure Value Handling

### Basic Usage

```go
sv := env.GetSecure("API_KEY")
if sv != nil {
    // Safe for logging — Masked()/String() never expose the secret.
    // With memory locking enabled the token gains a suffix:
    // " locked" / " lock-failed" / " unlocked"
    log.Println(sv.Masked()) // [SECURE:32 bytes]

    // Access the plaintext value (handle with care — never log or persist it)
    value := sv.Reveal()

    // Or get bytes (caller must clear)
    data := sv.Bytes()
    defer env.ClearBytes(data)

    // Cleanup when done
    sv.Close()
}
```

### Automatic Cleanup

```go
sv := env.NewSecureValue("secret")
// When sv is garbage collected, memory is automatically zeroed
// Or explicitly:
sv.Close() // Zero memory immediately
```

---

## Audit Logging

### Enable Auditing

```go
cfg := env.ProductionConfig()
cfg.AuditEnabled = true

// Use a file for audit output (recommended for production)
auditFile, err := os.OpenFile("/var/log/app/audit.json", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // 0600, not os.Create (0644)
if err != nil {
    log.Fatalf("failed to create audit file: %v", err)
}
defer auditFile.Close() // Ensure file is closed when done
cfg.AuditHandler = env.NewJSONAuditHandler(auditFile)

// Or use NopAuditHandler for testing
cfg.AuditHandler = env.NewNopAuditHandler()
```

### Audit Output Format

Each event is written as a single JSON line. The `key` field is **masked for
sensitive keys** as `[MASKED]`; non-sensitive keys are logged verbatim.
Optional fields (`file`, `masked`, `details`, `duration_ns`) are omitted when
empty.

```json
{
    "timestamp": "2026-03-11T10:30:00Z",
    "action": "set",
    "key": "[MASKED]",
    "reason": "loaded",
    "success": true,
    "masked": true
}
```

> Note: Sensitive keys loaded from files use the same reason `"loaded"` as
> other keys; sensitivity is reflected by the masked `key` field and
> `"masked": true`.

### Built-in Handlers

| Handler | Use Case |
|---------|----------|
| `JSONAuditHandler` | Structured logs, SIEM integration |
| `LogAuditHandler` | Standard Go log package |
| `ChannelAuditHandler` | Custom async processing (caller-owned channel) |
| `CloseableChannelHandler` | Async processing with owned channel lifecycle (`Close()` closes the channel) |
| `NopAuditHandler` | Disabled auditing |

### Audit Failure Semantics

**Default: fail-open.** Audit logging is best-effort — a handler error (full
disk, closed writer), a handler panic, or an event dropped because a channel
buffer is full never fails the configuration operation that emitted the
event. Operation results are independent of the audit pipeline.

Observability for lost events:

- `CloseableChannelHandler.DroppedEvents()` counts every event the handler
  discarded (full buffer with no consumer, or sends after `Close()`).
- The built-in auditor counts every event that never reached its handler in
  an internal `Failures` counter. That counter is not exposed through the
  public API — the fail-closed mode below is the observable surface for
  lost events.

**Opt-in: fail-closed.** Set `Config.AuditFailClosed` (with `AuditEnabled`)
to make a lost event fail the operation that emitted it: `LoadFiles`,
`Apply`, `Set` and `Delete` then return an error matching
`env.ErrAuditFailed` instead of succeeding silently. The built-in auditor
latches the first failure and reports it at the end of the operation; a
`CustomAuditor` participates by implementing `TakeFailure() error` (detected
via interface assertion, so the `AuditLogger` interface itself is unchanged).
With concurrent operations the latched failure is delivered to whichever
operation checks first — the signaling is best-effort, not exactly-once.

Once the built-in auditor is closed it stays disabled: re-enabling it is a
no-op (its handler's resources may already be released).

---

## Sensitive Data Detection

Keys containing these patterns (case-insensitive) are automatically masked:

```
# Authentication & Authorization
PASSWORD, PASSWD, PASS, PASSCODE, SECRET, TOKEN, AUTH, CREDENTIAL, PASSPHRASE, SESSION, COOKIE

# API & Keys
API_KEY, APIKEY, ACCESS_KEY, ACCESSKEY, SECRET_KEY, PRIVATE_KEY, PUBLIC_KEY, KEYSTORE

# Encryption & Security
PRIVATE, ENCRYPTION_KEY, ENCRYPT_KEY, DECRYPT_KEY, SIGNING_KEY, SIGN_KEY, VERIFY_KEY, CERT, SALT, NONCE

# Financial & Personal (PII)
SSN, SOCIAL_SECURITY, CREDIT_CARD, CREDITCARD, CARD_NUMBER, CARDNUMBER, CVV, CVC, CCV, PAN

# Crypto & Blockchain
MNEMONIC, SEED, RECOVERY, WALLET, PRIVATE_ADDRESS

# Database & Infrastructure
CONNECTION_STRING, CONN_STRING, CONN_STR, CONNSTRING, DATABASE_URL, DB_PASSWORD, DSN

# Password/PII spellings
PWD, USERNAME

# Cloud & Services
AWS_SECRET, AZURE_KEY, GCP_KEY, SERVICE_ACCOUNT

# HTTP auth headers
AUTHORIZATION
```

Matching is case-insensitive. Most patterns match as substrings — a key like
`MY_API_KEY` matches because it contains `API_KEY`. Separator spellings are
normalized before matching: `api-key`, `api.key` and `api@key` classify
exactly like `api_key` (the structured key space admits all four). Five short
tokens are matched only at identifier boundaries to avoid over-masking
ordinary words (`AUTH`, `PAN`, `PWD`, `PASS`, `USERNAME` — so `AUTHOR`,
`COMPANY`, `MONKEY`, `COMPASS` and `BYPASS` are not flagged, while `DB_AUTH`,
`MYSQL_PWD`, `DB_PASS` and the digit-suffixed legacy spellings `PASS1`,
`PWD1`, `AUTH2` still are; a digit run followed by another letter, as in
`PASS1D`, is not a boundary).

### Example

```go
// Key: DATABASE_PASSWORD
// In audit output (masked): [MASKED]
// In error messages (DefaultMaskKey): [MASKED]
```

---

## Security Best Practices

### Do

- Use `ProductionConfig()` in production environments
- Enable audit logging for compliance
- Use `SecureValue` for sensitive data
- Set `RequiredKeys` to fail fast on missing configuration
- Use `FailOnMissingFile: true` in production

### Don't

- Never log raw environment values
- Never store `SecureValue` pointers longer than needed
- Never disable `ValidateValues` in production
- Never allow untrusted input as file paths
- Avoid `Overload` / `OverwriteExisting = true` when environment variables injected by the deployment platform (container secrets, CI variables) must keep precedence over file values — `Overload` replaces existing process variables, `Load` never does

---

## Security Checklist

| Item | Status |
|------|--------|
| Input validation on all keys and values | Implemented |
| File size and line length limits | Implemented (all formats; a minified single-line JSON document must fit `MaxLineLength`, hard-capped at 64 KB) |
| Forbidden keys blocking | Implemented |
| Memory zeroing for sensitive data | Implemented for SecureValue's internal buffer (string copies from read APIs are NOT zeroable — see "Protection scope" above) |
| Audit logging support | Implemented |
| Thread-safe operations | Implemented |
| Race condition prevention | Verified (`go test -race ./...`) |
| Sensitive data masking in logs/errors | Implemented |
| Variable expansion cycle detection | Implemented |
| Hard limits to prevent DoS | Implemented |
| Flat-key collision rejection (nondeterministic resolution removed) | Implemented (always on, `ErrDuplicateKey`; the JSON flat fast path hands case-fold collisions — `{"a_b"}` vs `{"A_B"}` — to the same check) |
| Strict duplicate-key mode (`DuplicateKeyError`) | Implemented (opt-in; duplicate/collision errors mask sensitive key names like every other error field) |
| Root-shape gate (JSON) | Implemented — a bare scalar root (`"hello"`, `42`, `null`) is rejected instead of silently loading as an empty config |
| YAML indentation integrity | Implemented — a dedent that matches no enclosing indentation level is rejected (same rule as yaml.v3/PyYAML); keys can no longer be silently re-parented into a namespace their visible structure excludes them from. Each document registers its real first-content column as the indentation base, so a uniformly indented document loads and inconsistent root columns are rejected; a `": "` inside a trailing comment is never a key separator (the line fails loudly instead of silently degrading to an empty-value key) |
| YAML document markers | Known leniency, recorded by design: an indented `---`/`...` line (whitespace before the marker) still acts as a document marker; yaml.v3/PyYAML require column 0. Tightening would be a behavior change for multi-document streams |

---

## License

This project is licensed under the MIT License - see [LICENSE](../LICENSE) for details.
