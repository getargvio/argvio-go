package argvio

import (
	"context"
	"encoding/binary"
	"math/rand/v2"
	"sync/atomic"

	"go.opentelemetry.io/otel/trace"
)

// commandRun is the command being run. Its span is only emitted once the
// command ends, but its identity is chosen up front so that the steps
// recorded meanwhile can already name it as their parent.
type commandRun struct {
	span  trace.SpanContext
	steps atomic.Int32
	ended atomic.Bool // its span was recorded
}

// newRun chooses the identity of a command's span: in the trace of the span
// in ctx if the host CLI has one there, else in a new trace.
func newRun(ctx context.Context) *commandRun {
	cfg := trace.SpanContextConfig{TraceID: randomTraceID(), SpanID: randomSpanID(), TraceFlags: trace.FlagsSampled}
	if parent := trace.SpanContextFromContext(ctx); parent.IsValid() {
		cfg.TraceID, cfg.TraceFlags = parent.TraceID(), parent.TraceFlags()
	}
	return &commandRun{span: trace.NewSpanContext(cfg)}
}

// currentRun returns the command being run, starting one if
// RecordCommandInvocation was not called.
func (c *Client) currentRun(ctx context.Context) *commandRun {
	for {
		run := c.run.Load()
		if run != nil && !run.ended.Load() {
			return run
		}
		c.run.CompareAndSwap(run, newRun(ctx))
	}
}

// endRun ends the command being run and returns it, or nil if there is none.
// It stays the client's run, so that an error recorded right after the
// command, as cobrasdk does, still belongs to it.
func (c *Client) endRun() *commandRun {
	if run := c.run.Load(); run != nil && run.ended.CompareAndSwap(false, true) {
		return run
	}
	return nil
}

// eventContext returns the context to emit an event of the current command
// with, so that the event carries the trace and span ID of the command. A
// span the host CLI has in ctx is kept.
func (c *Client) eventContext(ctx context.Context) context.Context {
	run := c.run.Load()
	if run == nil || trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return trace.ContextWithSpanContext(ctx, run.span)
}

type runKey struct{}

// commandSpanContext returns the context to start run's command span with, so
// that the span gets the identity its steps and events were given. Without
// steps, a span the host CLI has put in ctx since the run began wins.
func commandSpanContext(ctx context.Context, run *commandRun) context.Context {
	if run == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if host := trace.SpanContextFromContext(ctx); host.TraceID() != run.span.TraceID() {
		if host.IsValid() && run.steps.Load() == 0 {
			return ctx
		}
		ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	}
	return context.WithValue(ctx, runKey{}, run)
}

// idGenerator gives a command span the identity in its context (see
// commandSpanContext) and every other span random IDs, like the SDK's own.
type idGenerator struct{}

func (idGenerator) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	if run, ok := ctx.Value(runKey{}).(*commandRun); ok {
		return run.span.TraceID(), run.span.SpanID()
	}
	return randomTraceID(), randomSpanID()
}

func (idGenerator) NewSpanID(ctx context.Context, _ trace.TraceID) trace.SpanID {
	if run, ok := ctx.Value(runKey{}).(*commandRun); ok {
		return run.span.SpanID()
	}
	return randomSpanID()
}

func randomTraceID() (id trace.TraceID) {
	for !id.IsValid() {
		binary.NativeEndian.PutUint64(id[:8], rand.Uint64()) //nolint:gosec // an ID, not a secret
		binary.NativeEndian.PutUint64(id[8:], rand.Uint64()) //nolint:gosec // an ID, not a secret
	}
	return id
}

func randomSpanID() (id trace.SpanID) {
	for !id.IsValid() {
		binary.NativeEndian.PutUint64(id[:], rand.Uint64()) //nolint:gosec // an ID, not a secret
	}
	return id
}
