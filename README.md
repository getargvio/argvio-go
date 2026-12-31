# argvio-go

A Go SDK for emitting CLI usage telemetry to Argvio's ingest server,
built around a tiered consent model that this package enforces on the
client side. Drops into a [Cobra](https://github.com/spf13/cobra) CLI
with one call; works standalone for any other Go CLI.

> **Status:** pre-v0.1.0. The taxonomy field list and exact wire values
> for `cli.analytics.tier` mirror what the server-side allowlist is
> expected to look like, but have not yet been checked against that
> file directly (see `TODO(schema)` comments in `tier.go` and
> `taxonomy.go`). Treat the public API shape as stable, the exact wire
> values as provisional until that's confirmed.

## Install

```bash
go get github.com/getargvio/argvio-go
```

## Quickstart: Cobra

```go
package main

import (
	"context"
	"os"
	"time"

	"github.com/getargvio/argvio-go"
	"github.com/getargvio/argvio-go/cobrasdk"
	"github.com/spf13/cobra"
)

func main() {
	rootCmd := &cobra.Command{
		Use:     "mycli",
		Version: "1.4.0",
	}
	// ... add subcommands as usual ...

	client, err := cobrasdk.Instrument(rootCmd, os.Getenv("ARGVIO_API_KEY"),
		argvio.WithEndpoint("otel-collector.internal.example.com:4317"),
	)
	if err != nil {
		// client is still safe to use — it degraded to a no-op. Log if you want.
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = client.Shutdown(ctx)
	}()

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
```

That one `cobrasdk.Instrument` call wires up automatic capture of
command path, flags used (names only), exit code, latency, help usage,
and classified errors across the whole command tree — see
[docs/cobra-integration.md](docs/cobra-integration.md) for exactly what
it hooks and how to compose it with your own `PersistentPreRunE`/
`HelpFunc` if you already have one.

## Quickstart: non-Cobra

```go
client, err := argvio.New(apiKey, "mycli", "1.4.0",
	argvio.WithEndpoint("otel-collector.internal.example.com:4317"),
)
if err != nil {
	// still safe to use, degraded to no-op
}
defer client.Shutdown(context.Background())

client.RecordSessionStart(ctx)
defer client.RecordSessionEnd(ctx)

start := time.Now()
err = runCommand()
client.RecordLatency(ctx, "mycli run", time.Since(start))
code := 0
if err != nil {
	code = 1
}
client.RecordExitCode(ctx, "mycli run", code)
```

## Consent tiers

Every signal this SDK emits carries a `cli.analytics.tier` attribute
and is shaped by the tier the current session resolved to:

| Tier | Adds |
|---|---|
| `Anonymous` (default) | aggregate invocation/session/exit counts only, no identifiers; vendor product counters and durations (`RecordCounter`, `RecordDuration`, `Client.Counter`, `Client.Duration`, see below) and command steps (`RecordStep`) |
| `Basic` | command path, names of the flags set and of those left at their default (never values), session and install IDs, error types and reasons, feature activations, process resource usage, binary size and startup overhead, shell, terminal, stdout TTY and Go runtime version, config customization count and auth state, when you report them |
| `Full` | reserved: nothing beyond `Basic` in this SDK |
| `Opt-in+` | raw error messages and stack traces, via `Client.OptIn()` only |

The SDK enforces this client-side — it is structurally difficult to
call a lower-tier function with a higher-tier field (e.g. `RecordError`
has no parameter for a stack trace at all; that only exists on the
`OptInScope` returned by `Client.OptIn()`, which itself only activates
at `TierOptIn`). Server-side allowlist stripping is a backstop, not the
primary mechanism. See [docs/consent.md](docs/consent.md) for the full
model, how `ConsentProvider` resolves the tier, and how to write your
own.

## Config customization and auth state

Two session facts only your CLI knows. Both are optional, and sent on the
session start event at `Basic` and above:

```go
client, err := argvio.New(apiKey, "mycli", version,
	// How many config keys differ from their defaults (a count, never names).
	argvio.WithConfigCustomizedCountFunc(func() int { return cfg.CountNonDefault() }),
	// authenticated, anonymous or unknown.
	argvio.WithAuthStateFunc(func() argvio.AuthState {
		if token == "" {
			return argvio.AuthStateAnonymous
		}
		return argvio.AuthStateAuthenticated
	}),
)
```

`WithConfigCustomizedCount(n)` and `WithAuthState(state)` take a fixed value
instead. The `Func` forms run once, at session start and only at `Basic` and
above; a callback that panics just leaves its attribute out. The count is
clamped to 0-1000 and an `AuthState` outside the three constants is dropped.
Only the number and the enum can be passed: never key names or values, and
never a user name, account ID or token. See
[docs/consent.md](docs/consent.md#config-customization-and-auth-state).

## Error reasons

`RecordError` accepts `argvio.WithReason("no-token")`, and the Cobra hooks
`cobrasdk.WithErrorReason` / `cobrasdk.WithErrorClassification` (category
and reason from one call, also used by `RecordExitError`): a fixed-vocabulary
cause within the error's category, sent as `cli.error.reason` at `Basic` and
above. It must match `^[a-z0-9][a-z0-9._-]*$` (at most 64 bytes) or it is
dropped. Never derive it from the error's text or user input; the SDK does
not scrub it.

## Product counters

```go
client.RecordCounter(ctx, "openapi.scheme", 1, argvio.WithLabel("bearer"))
```

Counts something specific to your product, with an optional label. Calls
are summed in memory and sent as one data point per name and label when the
client flushes, so a hot loop is cheap. A non-positive `n`, or a name or
label that is not `^[a-z0-9][a-z0-9._-]*$` or is over 64 bytes, is dropped
(not scrubbed).

> **Warning: counters are accepted at the anonymous tier.** They are sent
> even from CI and when the user has made no consent choice. The name and label
> go out as-is, so they must be fixed identifiers chosen in code, **never
> user input, file paths, host names, URLs, tokens or anything derived from
> them.** What is sent: the name, the label, the command name, and the usual
> CLI version, OS, architecture and CI flag; no session ID, and the install ID only at `Basic` and above (for reach). See
> [docs/consent.md](docs/consent.md#product-counters-are-accepted-at-the-anonymous-tier).

### Counters with dimensions

```go
vulns := client.Counter("vulns.found", argvio.Dims("severity", "check"))
vulns.Add(ctx, 1, "high", "bola")
```

When one label isn't enough, declare a handle once with up to three named
dimensions (`MaxDims`) and pass one value per key, in the same order, on each
call. Each is sent as a `cli.dim.<key>` attribute; the server breaks the
counter down by any of them. A call with the wrong number of values, or an
invalid one, is dropped. `client.Duration("scan.run", argvio.Dims("target"))`
does the same for durations, with `Record(ctx, d, values...)`. Same warning
as above: keys and values are sent at the anonymous tier and must be fixed
identifiers from code. See
[docs/consent.md](docs/consent.md#dimensions-are-accepted-at-the-anonymous-tier).

### Per-run values

```go
perScan := client.Value("scan.findings", argvio.Dims("severity"))
perScan.Record(ctx, float64(found[sev]), sev) // once per run, zeros included

client.Value("spec.size", argvio.WithUnit(argvio.UnitBytes)).Record(ctx, float64(len(spec)))
```

A quantity recorded once per run, such as findings per scan or operations
scanned, is sent as the `cli.value` histogram, so the server keeps its
distribution: percentiles, mean and the share of runs that recorded more
than zero. **Record zeros**: a run that records nothing isn't counted at all.
Units are `UnitCount` (default), `UnitBytes` and `UnitPercent`. Values must be
finite and not negative. Same anonymous-tier warning as counters.

### Package-level metrics

```go
var vulnsFound = argvio.NewCounter("vulns.found", argvio.Dims("severity", "check"))
var scanTime   = argvio.NewDuration("scan.time", argvio.Dims("kind"))
var opsInSpec  = argvio.NewValue("spec.operations", argvio.WithUnit(argvio.UnitCount))

vulnsFound.Add(ctx, 1, "high", "bola")
defer scanTime.Start(ctx, "openapi")()
opsInSpec.Record(ctx, float64(len(spec.Operations)))
```

`NewCounter`, `NewDuration` and `NewValue` return the same handles as
`client.Counter`, `client.Duration` and `client.Value`, but not tied to a
client: they record on the default one, looked up on every call. They can be
declared at package level before `argvio.New` runs, and are safe for
concurrent use.

- `argvio.New` registers the client it returns as the default, replacing any
  earlier one. Pass `argvio.WithoutDefault()` in a library, or when a program
  has several clients. `argvio.SetDefault(c)` sets it by hand (handy in
  tests; `SetDefault(nil)` clears it), and `argvio.Default()` returns it.
- With no default client, a disabled or shut down one, or a nil handle,
  every call does nothing. An invalid call is dropped: same rules as
  `client.Counter`, never a panic or an error.
- On a `Duration`, `Start(ctx, values...)` returns a function that records the
  time elapsed since `Start`, so it can be deferred; `StartLate(ctx)` returns
  a `func(values ...string)` for dimension values only known at the end:

  ```go
  done := scanTime.StartLate(ctx)
  err := scan()
  done(outcome(err))
  ```

  Both work on handles from `client.Duration` too, and record at most once.

## Product durations

```go
start := time.Now()
runExternalTool()
client.RecordDuration(ctx, "john.run", time.Since(start), argvio.WithMeasureLabel("hmac-sha256"))
```

Times something specific to your product, with an optional label. Calls
are aggregated in memory into a histogram (milliseconds) and sent as one data
point per name and label when the client flushes, so a hot loop is cheap. A
non-positive duration, or a name or label that is not
`^[a-z0-9][a-z0-9._-]*$` or is over 64 bytes, is dropped (not scrubbed).

> **Warning: durations are accepted at the anonymous tier.** Same rules as
> counters: the name and label go out as-is, so they must be fixed identifiers
> chosen in code, **never user input, file paths, host names, URLs, tokens or
> anything derived from them.** What is sent: the name, the label, the command
> name, and the usual CLI version, OS, architecture and CI flag; no session ID, and the install
> ID only at `Basic` and above (for reach). See
> [docs/consent.md](docs/consent.md#product-durations-are-accepted-at-the-anonymous-tier).

## Long-running commands (service mode)

A command that runs for hours or days (`serve`, a daemon, a watcher) is not
reported like a short command. A command span sent at exit would show nothing
while it runs, nothing at all if it is killed, and skew command latency.
Report it as a **service run** instead:

```go
svc := client.StartService(ctx, "mycli serve",
	argvio.WithHeartbeatInterval(15*time.Minute), // the default; 1m to 1h
)
err := server.ListenAndServe(ctx)
svc.Stop(ctx, argvio.StopReasonFor(err), exitCode)
```

With Cobra, mark the command and `cobrasdk` does the rest, including
`StopPanic` on a panic and a graceful `StopShutdown` when the command returns
a context cancellation (SIGTERM):

```go
cobrasdk.MarkService(serveCmd) // or Annotations: {"argvio.run": "service"}
```

What gets sent:

| Event | When | Carries |
|---|---|---|
| `cli.service.started` | once | command, heartbeat interval, deployment kind (`kubernetes`, `container`, `systemd`, `launchd`, `windows_service`, `unmanaged`; see `DetectDeployment`) |
| `cli.service.heartbeat` | every interval | uptime; at `Basic`+ current and peak resident memory and CPU time |
| `cli.service.stopped` | on `Stop` | uptime, stop reason, exit code; at `Basic`+ peak memory and CPU time |

Each lifecycle event is flushed when sent, not at exit. A process killed
before `Stop` stops sending heartbeats, and the server counts it as lost after
three intervals. No command span is sent for a service run.

At each heartbeat the client re-reads consent from its `ConsentProvider`. If
the user lowered their tier while the process runs, the lower tier applies to
every record from then on; raising it takes a restart.

In containers, whose file system (and stored install ID) is lost on restart,
set `ARGVIO_INSTALL_ID` to a UUID that stays the same for the deployment, so
restarts aren't counted as new installs. It is ignored when install IDs are
off (`WithInstallIDPath("")`).

Metrics are exported as deltas, so a process that exports every period (or a
CLI that exports once at exit) never has the same count added twice.

### Settings and gauges

How a server is configured is most of how it is used. Send a snapshot of its
settings when it starts, and again after a configuration reload:

```go
svc := client.StartService(ctx, "mycli serve",
	argvio.WithSettings(map[string]string{"storage": "postgres", "tls": "on"}),
	argvio.WithGauge("conns.open", func() float64 { return float64(pool.Open()) }),
)
// after a reload:
svc.ReportSettings(ctx, map[string]string{"storage": "sqlite", "tls": "off"})
```

> **Settings are sent at every tier.** Keys and values must be fixed
> identifiers from code (`^[a-z0-9][a-z0-9._-]*$`, 64 bytes): a backend name,
> `on`/`off`, a mode. Never a path, host, URL, port, user-typed size or secret.
> Invalid entries are dropped, and only the first 32 settings by key are sent.

A gauge is read at every heartbeat and recorded as a `cli.value` data point
(see [Per-run values](#per-run-values)), so the server reports its
distribution over the service's life. Negative, NaN or panicking readings are
skipped.

### Operations

A long-running process handles many operations: HTTP routes, RPC methods,
jobs. `RecordOperation` aggregates them in the process (a histogram per name,
kind and outcome, exported periodically), so a call per request is cheap and
never sends one record per request:

```go
client.RecordOperation(ctx, "job.reindex", argvio.OperationJob, argvio.OutcomeOK, elapsed)
```

Ready-made integrations record them for you:

```go
// net/http: the route template from http.ServeMux (Go 1.22 patterns),
// or any router via httpsdk.WithRoute.
http.ListenAndServe(addr, httpsdk.Middleware(client, mux))

// gRPC: the full method name.
grpc.NewServer(
	grpc.ChainUnaryInterceptor(grpcsdk.UnaryServerInterceptor(client)),
	grpc.ChainStreamInterceptor(grpcsdk.StreamServerInterceptor(client)),
)
```

> **Operation names are templates.** They are accepted at every tier,
> anonymous included, so a name must come from the product's code or router
> (`GET /users/{id}`, `/pkg.Service/Method`), never a concrete path or query
> string. The SDK drops names that fail the server's pattern and, past 200
> distinct names in a process, records new ones as `other`. Requests that
> match no route are recorded as `unmatched`.

The outcome is `ok`, `client_error` (HTTP 4xx, a bad gRPC request),
`server_error` (HTTP 5xx, a panic, other gRPC errors) or `canceled`. At
`Basic`+ each data point carries the install ID, so the server can count the
installs using each operation.

## Outcome of a command

A non-zero exit code counts as a failure by default. A scanner or a linter
also exits non-zero to say it found something, often with the same code as
when it breaks, so each CLI can decide:

```go
cobrasdk.InstrumentCobra(rootCmd, client, cobrasdk.WithOutcome(func(e cobrasdk.Exit) argvio.CommandOutcome {
	if e.Code == 1 && e.Err == nil { // found something; a failure has an error
		return argvio.CommandSuccess
	}
	return argvio.CommandOutcomeByExitCode
}))
```

A run declared a success records no error and doesn't count in the error rate.
Its exit code is still reported. Without Cobra, set `CommandResult.Outcome`.

## Steps of a command

A command that does several distinct things (the checks of a scan, the phases
of a build) can report each one, so a trace of the run shows what it did, how
long each part took and how it ended:

```go
client.RecordStep(ctx, argvio.Step{
	Name:          "jwt.alg_none",
	Status:        argvio.StepOK, // or StepSkipped, StepError with a Reason
	Start:         start,
	Duration:      time.Since(start),
	Runs:          12, // one step over 12 items, reported once
	Findings:      []string{"jwt-alg-none"},
	CleanFindings: []string{"jwt-weak-secret"},
})
```

Each step is a `cli.step.<name>` span under the command's own span. Record
steps before the command ends (`cobrasdk` records the command for you). At
most 400 are sent per command, so report a step repeated over many items once,
with `Runs`.

> **Steps are accepted at every tier**, anonymous included, like counters.
> Names, reasons and findings must be identifiers fixed in your code, never
> user input. Values that don't match `^[a-z0-9][a-z0-9._-]*$` are dropped.

## Pointing at a collector

There is no hosted default endpoint — pass `WithEndpoint` explicitly.
If it's omitted, `New` falls back to the standard
`OTEL_EXPORTER_OTLP_ENDPOINT` environment variable; if that's also
unset, `New` returns a disabled no-op `Client` alongside a non-nil
error (same degrade-safe behavior as any other construction failure).

```go
client, err := argvio.New(apiKey, "mycli", "1.4.0",
	argvio.WithEndpoint("otel-collector.internal.example.com:4317"),
)
```

For a collector running on `localhost` without TLS (e.g. during local
development), also pass `WithInsecure`:

```go
client, err := argvio.New(apiKey, "mycli", "1.4.0",
	argvio.WithEndpoint("localhost:4317"),
	argvio.WithInsecure(),
)
```

`WithEndpoint` also accepts a URL (`https://collector.example.com:4317`),
the form `OTEL_EXPORTER_OTLP_ENDPOINT` normally uses; an `http://`
scheme implies `WithInsecure`. If the target only accepts OTLP/HTTP
rather than gRPC (common behind corporate proxies), add
`WithHTTPTransport()` and pass a base URL — the per-signal path
(`/v1/traces`, `/v1/metrics`, `/v1/logs`) is appended for you.

> **Note:** `OTEL_EXPORTER_OTLP_ENDPOINT` is the only `OTEL_*` variable
> argvio itself reads. The endpoint, auth header, and timeouts are
> always set explicitly, so your CLI's own OTel configuration can't
> redirect them. The underlying OTel exporters still apply standard
> variables for settings argvio leaves unset, such as
> `OTEL_EXPORTER_OTLP_CERTIFICATE` or `OTEL_EXPORTER_OTLP_COMPRESSION`. If your CLI's
> environment happens to define `OTEL_EXPORTER_OTLP_ENDPOINT` for that
> unrelated instrumentation and you don't want it reused here, pass
> `argvio.WithDisableOTELEnvFallback()` so a missing `WithEndpoint`
> always fails construction instead of silently picking it up:
>
> ```go
> client, err := argvio.New(apiKey, "mycli", "1.4.0",
> 	argvio.WithEndpoint(cfg.TelemetryEndpoint), // may be empty
> 	argvio.WithDisableOTELEnvFallback(),
> )
> ```

## Disabling telemetry

```go
client, _ := argvio.New(apiKey, "mycli", "1.4.0", argvio.WithDisabled())
```

or set `ARGVIO_DISABLED=1`. Either produces a `Client` that performs
**zero network calls** and adds negligible overhead — proven by
`TestClientDisabledIsZeroNetworkCalls` and `BenchmarkDisabledClientCommand`
in this repo, not just claimed.

The `DO_NOT_TRACK` environment variable ([convention](https://do-not-track.dev))
is also honored automatically: if set to a truthy value, the client
disables itself the same way. Running in CI (common CI env vars
detected automatically) caps the default tier at `Anonymous` rather
than disabling outright — see `EnvConsentProvider`'s doc comment for
the reasoning.

## Performance

Telemetry is dispatched to a bounded background queue and never blocks
command execution; on overflow, records are dropped and counted
in-process (`Client.Stats().QueueOverflowDropped`), never applying
backpressure to the host CLI. Measured on the CI runner (see
`bench_test.go`):

```
BenchmarkUninstrumentedCommand   48 ns/op      0 B/op   0 allocs/op
BenchmarkInstrumentedCommand   1426 ns/op   2079 B/op  19 allocs/op   (3 Record* calls)
BenchmarkDisabledClientCommand   83 ns/op      0 B/op   0 allocs/op
```

That's roughly **475ns per `Record*` call** synchronously, well under
this SDK's target budget of 10µs/call — the actual network export
happens asynchronously on a background goroutine and isn't part of that
number.

## Reliability

No exported function panics under any input (nil client, network
failure, malformed consent config, unreachable endpoint) — see
`TestNilClientMethodsNeverPanic` and the fuzz-adjacent tests in
`consent_test.go`. Every network path respects `ctx` cancellation and
has an overridable timeout.

## Documentation

- [docs/consent.md](docs/consent.md) — the tier model in depth
- [docs/cobra-integration.md](docs/cobra-integration.md) — what
  `cobrasdk` captures automatically, what still needs a manual call,
  hook-chaining, and a worked multi-command example
- [CONTRIBUTING.md](CONTRIBUTING.md) — ground rules for changes here
  (this SDK is embedded in many vendors' CLIs; treat it accordingly)

## License

MIT — see [LICENSE](LICENSE).
