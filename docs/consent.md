# Consent model

This document describes the four-tier consent model from this SDK's
perspective: what each tier unlocks, how the tier for a session gets
resolved, and how to plug in your own storage for the user's choice.

> **Schema status:** the tier→field mapping below mirrors what this SDK
> was scaffolded against. It has not yet been checked line-by-line
> against the server-side allowlist file (`public`'s source of truth).
> Search this repo for `TODO(schema)` before relying on exact wire
> values in a production integration; the shape of the API (which
> function requires which tier) is stable regardless.

## The four tiers

```go
const (
	TierAnonymous Tier = iota // default
	TierBasic
	TierFull
	TierOptIn
)
```

Tiers are strictly ordered — each is a superset of the tier below it.
`Tier.Allows(required)` is how the SDK (and you, if you want) checks
this: `TierFull.Allows(TierBasic) == true`, `TierBasic.Allows(TierFull)
== false`.

### TierAnonymous (default)

No persistent or cross-invocation identifiers, no command path, no flag
names. Every taxonomy function still emits *something* at this tier —
an aggregate counter increment — so vendors get install/usage volume
numbers even from users who've never made a choice.

| Function | What's emitted at Anonymous |
|---|---|
| `RecordSessionStart`/`End` | `cli.sessions` counter increment only; no binary size, startup time, environment, config count or auth state |
| `RecordCommandInvocation` | `cli.invocations` counter increment only |
| `RecordExitCode` | exit code, no command path |
| `RecordLatency` | duration, no command path |
| `RecordHelpFlagUsage` | a bare "help was used" event, no command path |
| `RecordError` | `cli.errors` counter increment by command; no category, no event |
| `RecordFeatureActivated` | nothing |
| `RecordUnknownCommand` | bare `cli.command.unknown` event: an attempt happened, nothing else (see [Unknown commands](#unknown-commands)) |
| `RecordCounter` | a `cli.counter` data point: counter name, optional label, command name (see [Product counters](#product-counters-are-accepted-at-the-anonymous-tier)) |
| `RecordDuration` | a `cli.measure` histogram point: measure name, optional label, command name (see [Product durations](#product-durations-are-accepted-at-the-anonymous-tier)) |
| `RecordCommand` | the `cli.command.<name>` span, metrics and completed event: command name, exit code, duration and, when declared, the outcome (`success` or `failure`) |
| `RecordStep` | a `cli.step.<name>` span: step name, status, reason, run and request counts and finding identifiers, all fixed in your code. Steps share a trace ID, random per command, with the command's span and its events |

### TierBasic

Adds command path (`cmd.CommandPath()`, e.g. `"mycli sub subsub"`) and
flag *names* (never values — see below) to `RecordCommandInvocation`,
and adds the command path attribute to `RecordExitCode`,
`RecordLatency`, and `RecordHelpFlagUsage`.

Also adds:
- A per-process session correlation ID (`AttrSessionID`) — a random value
  generated once per `Client`, not a user or device identifier, and not
  persisted anywhere — and a per-install ID (`AttrInstallID`), a random
  UUID persisted in the CLI's config directory. Both are attached to the
  session start, command invoked, command completed and error events, so
  the server can follow one install across invocations.
- `RecordFeatureActivated` starts emitting a `cli.feature.activated` event:
  the feature name, the command name when `RecordCommandInvocation` has
  already run, and the session and install IDs. The feature name is free
  text supplied by your code, so pass a fixed identifier (for example
  `"deploy.dry-run"`), never anything derived from user input. It is cut to
  64 bytes, and each distinct feature is sent at most once per process; the
  server works out an install's first use of a feature itself.
- `RecordCommand` adds two lists of flag names to the `cli.command.<name>`
  span: `cli.flag.names`, the flags the user set, and `cli.flag.defaults`,
  the others the command accepts, which ran with their default. Neither
  carries a value, not even a default one, since a default can be computed on
  the user's machine.
- `RecordCommand` adds the process's resource usage to the
  `cli.command.<name>` span: `cli.process.peak_rss_bytes` (peak resident
  memory, in bytes) and `cli.process.cpu_time_ms` (user plus system CPU
  time, in milliseconds). Nothing is sent for these at `TierAnonymous`, and
  the OS counters are not even read there. They are not on the
  `cli.command.completed` event. See
  [Process resource usage](#process-resource-usage) below.
- `RecordSessionStart` adds the executable's size,
  `cli.binary.size_bytes` (bytes), and the startup overhead,
  `cli.startup.duration_ms` (milliseconds), to the `cli.session.started`
  event. Nothing is measured for these at `TierAnonymous`. See
  [Binary size and startup overhead](#binary-size-and-startup-overhead)
  below.
- `RecordSessionStart` also adds the environment the CLI runs in to the
  `cli.session.started` event: shell (`cli.shell`), terminal emulator
  (`cli.terminal`), whether stdout is a terminal (`cli.stdout.is_tty`) and
  the Go runtime (`cli.runtime.name`, `cli.runtime.version`). Nothing is
  detected at `TierAnonymous`. See
  [Shell, terminal and runtime](#shell-terminal-and-runtime) below.
- `RecordSessionStart` also adds, when the vendor configures them, how many
  configuration keys differ from their defaults (`cli.config.customized_count`)
  and whether the user is signed in (`cli.auth.state`). Nothing is read or
  sent at `TierAnonymous`. See
  [Config customization and auth state](#config-customization-and-auth-state)
  below.
- `RecordError` starts emitting a `cli.error.raised` event: category
  (`ErrorCategory`, e.g. `ErrorCategoryNetwork`) plus command path. Never
  a message or stack trace — see TierOptIn.
- `RecordError` with `WithReason` adds a vendor-assigned reason,
  `cli.error.reason`, to both that event and the `cli.errors` counter: a
  finer cause within the category (for example `"no-token"`). It is a
  fixed identifier your code chooses, never the error's text, and nothing
  is sent for it at `TierAnonymous`. It must match
  `^[a-z0-9][a-z0-9._-]*$` and be at most 64 bytes; a reason that doesn't
  is dropped (the error is still recorded without it), not scrubbed or
  truncated. See [Error reasons](#error-reasons).

### TierFull

Reserved. The server allowlist permits some fields at this level, but this
SDK sends nothing here beyond TierBasic.

### TierOptIn

Raw error detail: message and, optionally, stack trace. This is
**only** reachable through `Client.OptIn()`:

```go
if scope, ok := client.OptIn(); ok {
    scope.RecordErrorDetail(ctx, cmd.CommandPath(), err)
    // or, to also attach a stack trace:
    scope.RecordErrorDetailWithStack(ctx, cmd.CommandPath(), err, debug.Stack())
}
```

`OptIn()` returns `ok == false` at every other tier, and the
`*OptInScope` it returns in that case is a safe, inert no-op — there is
no other function anywhere in this package that accepts a raw error
message or stack trace. This is deliberate: it should be structurally
impossible for a `RecordError` call site written against a lower tier
to accidentally leak detail, not just a runtime check.

## Process resource usage

At `TierBasic` and above, `RecordCommand` reads the process's resource
counters once, when it is called, and attaches two integers to the command
span so vendors can spot memory and CPU regressions between releases:

| Attribute | Meaning | Unit |
|---|---|---|
| `cli.process.peak_rss_bytes` | Peak resident set size | bytes |
| `cli.process.cpu_time_ms` | User plus system CPU time | milliseconds |

They are read with `getrusage(RUSAGE_SELF)` (no cgo, no sampling thread,
no allocation) on Linux, macOS, FreeBSD, NetBSD and OpenBSD. On other
platforms, such as Windows, or if the OS call fails, the attributes are
omitted rather than sent as zero; a measure that reads as zero or negative
is omitted too. A failure here never affects the host CLI or the rest of
the span.

The values are for the whole process, not one command. A CLI process
normally runs a single command, so that is what a vendor wants, but in a
long-lived or multi-command process (a daemon, a REPL, a test harness) they
are cumulative since the process started, and peak memory can never go down.
CPU time may exceed the command's duration on multi-core machines.

## Binary size and startup overhead

At `TierBasic` and above, `RecordSessionStart` attaches two integers to the
`cli.session.started` event, so vendors can see how their CLI's size and
startup cost change from release to release:

| Attribute | Meaning | Unit |
|---|---|---|
| `cli.binary.size_bytes` | Size of the running executable | bytes |
| `cli.startup.duration_ms` | Time from this package loading until `RecordSessionStart` is called | milliseconds |

Both are sent once per process, on the session start only, never per
command.

The size is one `os.Executable` and one `stat` (symlinks are followed),
done once per `Client` off the caller's goroutine. It is omitted if the
path can't be resolved, the `stat` fails, or the file reports no size.

Go has no portable process start time, so the startup overhead is measured
from the SDK's package initialisation. It therefore **excludes** the Go
runtime's own start-up and the `init` of every package loaded before this
one (all of this SDK's dependencies, and any package the CLI imports ahead
of it), so it understates the true figure. Compare it between releases of
the same CLI rather than against other CLIs. `cobrasdk` calls
`RecordSessionStart` just before the command runs, which is the end point
the figure is meant to measure; if you call it yourself, do so at the same
place in every release. A startup of 0 ms is a real measurement and is
sent; a value that can't be measured is omitted, never sent as zero.

## Shell, terminal and runtime

At `TierBasic` and above, `RecordSessionStart` attaches a few facts about
the environment to the `cli.session.started` event, so vendors can see
which shells and terminals their users run in, whether output is piped
or interactive, and which Go version the CLI is built with:

| Attribute | Type | Meaning |
|---|---|---|
| `cli.shell` | string | The user's shell: `bash`, `zsh`, `fish`, `sh`, `dash`, `ksh`, `tcsh`, `csh`, `nushell`, `elvish`, `xonsh`, `powershell`, `cmd`, or `other` |
| `cli.terminal` | string | The terminal emulator: `apple_terminal`, `iterm2`, `vscode`, `windows_terminal`, `wezterm`, `kitty`, `alacritty`, `ghostty`, `hyper`, `warp`, `konsole`, `vte`, `jetbrains`, `tmux`, `screen`, `other`, or `unknown` |
| `cli.stdout.is_tty` | bool | Whether stdout is a terminal (`true`) or piped or redirected (`false`) |
| `cli.runtime.name` | string | Always `go` |
| `cli.runtime.version` | string | The Go release, for example `1.22.1`, with any build suffix removed |

Sent once per process, on session start only.

These values are the privacy control, so none of them is ever an
environment value passed through. The shell comes from the name of
`$SHELL` (the path is dropped), the terminal from which well-known
variables are set (`TERM_PROGRAM`, `WT_SESSION`, `KITTY_WINDOW_ID`,
`ALACRITTY_*`, `VTE_VERSION`, `TMUX` and so on), and each is looked up in
a fixed table. A shell or `TERM_PROGRAM` that isn't in the table is
`other`; a terminal with no marker at all is `unknown`. `TERM` and every
other variable are never read. A spoofed or garbage value can therefore
only ever land in `other`. The tables live in `environment.go`.

On Windows, where `$SHELL` is normally unset, the shell is a best-effort
guess: PowerShell if `PSModulePath` has the per-user PowerShell modules
entry PowerShell adds to it, else `cmd` if `ComSpec` is set. A `cmd.exe`
started from PowerShell inherits that variable and reads as PowerShell.
Under a multiplexer, the terminal underneath is reported when a marker
names it; `tmux` or `screen` only when nothing else does.

Detection is local and read-only: environment variables and one `stat` of
stdout, with no subprocess, done once off the caller's goroutine. `/dev/null`
counts as not a terminal. Whatever can't be detected is omitted, never sent
as a guess: no shell when `$SHELL` is unset on Unix, no TTY flag when
stdout can't be stat'ed, no runtime version for a toolchain built from
source.

## Config customization and auth state

At `TierBasic` and above, `RecordSessionStart` attaches two facts that only
your CLI knows, if you configure them, so you can see how far users depart
from the defaults and how many are signed in:

| Attribute | Type | Set with | Meaning |
|---|---|---|---|
| `cli.config.customized_count` | int | `WithConfigCustomizedCount(n)` or `WithConfigCustomizedCountFunc(fn)` | How many configuration keys differ from their defaults, clamped to 0-1000 |
| `cli.auth.state` | string | `WithAuthState(s)` or `WithAuthStateFunc(fn)` | `authenticated`, `anonymous` or `unknown` (the `AuthState` constants) |

Both are omitted unless you set them, and nothing is sent at `TierAnonymous`.
The `Func` forms run once, when `RecordSessionStart` is called, and only at
`TierBasic` and above, so a user who hasn't consented never has their
configuration or credentials read on telemetry's behalf. They run on the
caller's goroutine, so keep them fast. A callback that panics, or returns an
`AuthState` outside the three constants, just leaves its attribute out; it
never reaches the host CLI.

**What you must not pass.** The API only accepts an `int` and an `AuthState`,
so key names, values, paths, user names, account IDs and tokens cannot be
sent through it. Compute the count yourself, from the keys that differ from
their defaults; don't derive it from anything secret. Report
`AuthStateUnknown` rather than guessing when you can't tell.


## Error reasons

`RecordError` takes an optional `WithReason(reason)`, and the Cobra hooks an
optional `WithErrorReason` (or `WithErrorClassification`, which returns the
category and the reason from one call). The reason is sent as
`cli.error.reason` on the `cli.error.raised` event and the `cli.errors`
counter, at `TierBasic` and above only.

It exists so a vendor with a short, fixed list of failure causes (`"no-token"`,
`"invalid-url"`, `"config-unreadable"`) can tell them apart within a category.
It must be a code-defined identifier, never the error's message, anything
derived from user input, or a path, host name, URL or token. The SDK does not
scrub it: it only drops a value that does not match `^[a-z0-9][a-z0-9._-]*$`
or is longer than 64 bytes. Raw error text is a different, opt-in-only field
(see [TierOptIn](#tieroptin)).

## Product counters are accepted at the anonymous tier

> **Warning.** `RecordCounter` is accepted at **every** tier, including
> `TierAnonymous`: a counter is sent from CI, where the tier is capped at
> anonymous, and whenever the user has made no consent choice. Only
> `DO_NOT_TRACK`, `WithDisabled` or a disabled client stop it. Its name
> and label are strings your code chooses and the SDK sends as-is, so they
> must be **fixed identifiers chosen in code** (`"openapi.scheme"`,
> `"bearer"`), **never user input, file paths, host names, URLs, tokens, or
> anything derived from them.**

What is sent, per distinct counter name, label and command:

| Attribute | Tier | Notes |
|---|---|---|
| `cli.counter.name` | Anonymous | required; `^[a-z0-9][a-z0-9._-]*$`, at most 64 bytes |
| `cli.counter.label` | Anonymous | optional, via `WithLabel`; same rules |
| `cli.command.name` | Anonymous | the command last passed to `RecordCommandInvocation`, when there was one |
| the value | Anonymous | a monotonic sum, unit `1` |
| `cli.version`, `cli.os`, `cli.arch`, `cli.is_ci` | Anonymous | the resource attributes every signal carries |

No session ID is attached, at any tier. At `Basic` and above the install
ID (`cli.install_id`) is, so the server can count the installs a metric
reached; below `Basic` it never is. A name or label that does
not match the pattern, or is longer than 64 bytes, is dropped along with its
counter rather than scrubbed or truncated; a non-positive increment is
ignored. Increments are summed in memory and sent as one data point per name
and label when the client flushes, not one record per call.

## Product durations are accepted at the anonymous tier

> **Warning.** `RecordDuration` is accepted at **every** tier, including
> `TierAnonymous`, exactly like `RecordCounter`: it is sent from CI and
> whenever the user has made no consent choice. Only `DO_NOT_TRACK`,
> `WithDisabled` or a disabled client stop it. Its name and label are strings
> your code chooses and the SDK sends as-is, so they must be **fixed
> identifiers chosen in code** (`"john.run"`, `"hmac-sha256"`), **never user
> input, file paths, host names, URLs, tokens, or anything derived from
> them.**

What is sent, per distinct measure name, label and command:

| Attribute | Tier | Notes |
|---|---|---|
| `cli.measure.name` | Anonymous | required; `^[a-z0-9][a-z0-9._-]*$`, at most 64 bytes |
| `cli.measure.label` | Anonymous | optional, via `WithMeasureLabel`; same rules |
| `cli.command.name` | Anonymous | the command last passed to `RecordCommandInvocation`, when there was one |
| the value | Anonymous | a histogram of durations, unit `ms`, with fixed bucket boundaries (1, 5, 10, 50, 100, 500, 1000, 5000, 10000, 60000, 300000) |
| `cli.version`, `cli.os`, `cli.arch`, `cli.is_ci` | Anonymous | the resource attributes every signal carries |

No session ID is attached, at any tier. At `Basic` and above the install
ID (`cli.install_id`) is, so the server can count the installs a metric
reached; below `Basic` it never is. A name or label that does
not match the pattern, or is longer than 64 bytes, is dropped along with its
measure rather than scrubbed or truncated; a non-positive duration is
ignored. Durations are aggregated in memory and sent as one data point per
name and label when the client flushes, not one record per call.

## Product values are accepted at the anonymous tier

> **Warning.** `Client.Value` handles send the `cli.value` histogram at
> **every** tier, including `TierAnonymous`, like counters. Names, dimension
> keys and values must be fixed identifiers chosen in code.

| Attribute | Tier | Notes |
|---|---|---|
| `cli.value.name` | Anonymous | required; same rules as a counter name |
| `cli.value.unit` | Anonymous | `1`, `By` or `%`, from `WithUnit` |
| `cli.dim.<key>` | Anonymous | one per key declared with `Dims` |
| `cli.command.name` | Anonymous | the command last passed to `RecordCommandInvocation` |
| the value | Anonymous | a histogram with fixed bounds 0, 1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 5000, 10000, 100000 |

No session ID is attached. A negative or non-finite value, or an invalid
name, key, value or unit, drops the call.

## Dimensions are accepted at the anonymous tier

> **Warning.** `Client.Counter` and `Client.Duration` handles send the same
> `cli.counter` and `cli.measure` metrics as `RecordCounter` and
> `RecordDuration`, at **every** tier including `TierAnonymous`. Each
> dimension declared with `Dims` adds one more string your code chooses to
> every data point, so keys and values must be **fixed identifiers chosen in
> code** (`"severity"`, `"high"`, `"bola"`), **never user input, file paths,
> host names, URLs, tokens, or anything derived from them.**

What a handle adds to the attributes listed above, per distinct name,
dimension values and command:

| Attribute | Tier | Notes |
|---|---|---|
| `cli.dim.<key>` | Anonymous | one per key declared with `Dims`, at most `MaxDims` (3); key and value `^[a-z0-9][a-z0-9._-]*$`, at most 64 bytes |

A handle sends no label. A handle with an invalid or repeated key, or more
than `MaxDims` keys, drops every call; a call with the wrong number of values
or an invalid value is dropped, never sent without it, so it can't merge into
another series. The server stores the dimensions as one tuple per data point
and caps the distinct values per key (`public.max_dim_values_per_key`),
storing new ones past the cap as `other`.

## Unknown commands

`RecordUnknownCommand` reports one attempt to run a command that does not exist,
as the `cli.command.unknown` event, so vendors can see how often users mistype
commands and which ones they were reaching for.

| Tier | What is sent |
|---|---|
| `TierAnonymous` | The event alone: a bare attempt, which still counts toward the attempt rate. No attributes beyond the tier and the resource attributes every record carries. |
| `TierBasic` and above | Also `cli.command.suggestion`: the nearest *known* command, as a dotted name (`deploy.push`), when one is close enough. Omitted otherwise. |

Nothing else is ever attached, at any tier: no command name, flag names,
session or install ID, error attribute, and the log body is empty (the server
discards it even at `TierFull` and above).

**What the user typed is never sent, logged or stored, in any tier.** A mistyped
command is arbitrary input and may be a token, a path or a sentence, so
`RecordUnknownCommand` has no parameter for it. Its one argument, `suggestion`,
must come from the CLI's own command table:

- it is sent only if it names a command registered with `SetKnownCommands` (the
  `cobrasdk` integration registers the whole command tree for you), and what is
  sent is the registered name, never the caller's string; anything else is
  dropped and the attempt is still recorded, without it;
- the nearest command is chosen by edit distance (at most 2 by default, cobra's
  `SuggestionsMinimumDistance`), never because its name starts with or contains
  the typed text, and only among commands that are not hidden. Typed text longer
  than 128 bytes gets no suggestion.

An attempt is not an invocation: it is not counted in `cli.command.invocations`
and produces no span.

## What's never captured, at any tier

**Flag values.** `RecordCommandInvocation` only ever accepts flag
*names* (`[]string`). There is no tier, no option, and no builder
anywhere in this SDK that accepts flag values. Flag values are
arbitrary free-form input a user typed — potentially secrets, paths, or
anything else — and this package doesn't try to be clever about
scrubbing that (see the root task's "no automatic PII scrubbing"
non-goal). If you need to understand *how* a flag was used, capture
that yourself via `RecordError`'s category or your own out-of-band
logging, scoped to your own judgment about what's safe.

## How the tier gets resolved

`argvio.New` resolves one tier for the whole `Client` (and therefore
the whole process — CLI invocations are short-lived, so consent isn't
expected to change mid-command; long-running commands are the exception,
below):

1. If a `ConsentProvider` was supplied via `argvio.WithConsentProvider`,
   its `Resolve` is called once (with an internal timeout). If it
   succeeds, that tier is used.
2. Otherwise (no provider, or the provider errored/timed out), the tier
   from `argvio.WithDefaultTier` is used — `TierAnonymous` if that
   wasn't set either.

Once resolved, the tier never goes up for the `Client`'s lifetime. There
is no code path that re-escalates it later, including from inside
`Record*` calls — every call re-checks the tier in force against what
it's trying to emit and drops (never upgrades) on mismatch.

**Long-running commands.** A service run (`Client.StartService`) can last
days, during which the user may change their mind. At every heartbeat the
`Client` calls the provider's `Resolve` again (an error counts as the default
tier, as above). A lower tier applies at once, to every record the `Client`
sends from then on: below `Basic` the session and install IDs, resource usage
and every other `Basic` field stop. A higher tier is ignored until the
process restarts, so one process never sends more than it started with.

## `ConsentProvider`

```go
type ConsentProvider interface {
	Resolve(ctx context.Context) (Tier, error)
}
```

Implementations must not panic (not enforced by the interface, but
`Client` construction recovers around every call, so a panicking
provider degrades to `TierAnonymous` rather than crashing the host CLI)
and should not block indefinitely.

### Composing providers

`ChainProviders(providers...)` tries each in order and uses the first
one that resolves without error — useful for "env override, then
stored file, then anonymous default":

```go
provider := argvio.ChainProviders(
	argvio.EnvConsentProvider{},                          // caps at Anonymous in CI
	argvio.NewFileConsentProvider("mycli"),                // the user's stored choice
	argvio.StaticProvider{Tier: argvio.TierAnonymous},     // fail-safe default
)
client, err := argvio.New(apiKey, "mycli", version,
	argvio.WithConsentProvider(provider),
)
```

### The reference file-based provider

`FileConsentProvider` stores the chosen tier as JSON
(`{"tier":"basic"}`) at a conventional per-CLI path:
`filepath.Join(os.UserConfigDir(), cliName, "argvio-consent.json")` —
which resolves to `$XDG_CONFIG_HOME` (or `~/.config`) on Linux,
`~/Library/Application Support` on macOS, and `%AppData%` on Windows,
via the standard library's `os.UserConfigDir`. Namespacing under your
CLI's own name avoids collisions with other CLIs that also embed this
SDK.

Use it to both read and persist a user's choice, e.g. from a first-run
prompt:

```go
fp := argvio.NewFileConsentProvider("mycli")
tier := promptUserForTier() // your own UX
_ = fp.Store(tier)
```

A missing, unreadable, or malformed file resolves as an error (never a
panic), so always place `FileConsentProvider` inside `ChainProviders`
with a fallback, or accept that `argvio.New` will fall back to
`WithDefaultTier` on its own.

### `DO_NOT_TRACK` and CI

These are handled outside `ConsentProvider` entirely, in `argvio.New`
itself:

- `DO_NOT_TRACK` (see [do-not-track.dev](https://do-not-track.dev)),
  when set to a truthy value, forces the client into full disabled
  mode — zero network calls — the same as `WithDisabled()`. This is a
  standing, explicit opt-out signal a user or environment sets
  deliberately, so it's honored as "no telemetry," not "least
  telemetry."
- CI environments (detected via common CI provider env vars — see
  `IsCI()`) are **not** disabled by default, but `EnvConsentProvider`
  caps the tier at `Anonymous` when placed in your provider chain.
  Reasoning: CI runs are unattended and don't represent any single
  human's consent choice, but aggregate install/build telemetry from CI
  still has real product value and carries no identifying fields at
  `TierAnonymous` by construction. If you want CI fully silent instead,
  check `argvio.IsCI()` yourself and pass `WithDisabled()`.

### Writing your own `ConsentProvider`

Anything that can produce a `Tier` from `context.Context` works —
reading a flag your CLI already parses, calling out to an OS keychain,
prompting interactively on first run, or looking at an enterprise
policy file. Keep `Resolve` fast and non-blocking-ish (it runs once,
with an internal timeout, during `argvio.New`) and let it return an
error rather than panic when it can't determine a tier.
