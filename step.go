package argvio

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// SpanStepPrefix prefixes the name of the span RecordStep emits for each
// step (e.g. "cli.step.jwt.alg_none").
const SpanStepPrefix = "cli.step."

// Attributes of a step span, from the server's allowlist.
const (
	AttrStepName          = "cli.step.name"
	AttrStepStatus        = "cli.step.status"
	AttrStepReason        = "cli.step.reason"
	AttrStepRuns          = "cli.step.runs"
	AttrStepFailedRuns    = "cli.step.failed_runs"
	AttrStepRequests      = "cli.step.requests"
	AttrStepFindings      = "cli.step.findings"
	AttrStepCleanFindings = "cli.step.clean_findings"
)

// maxSteps bounds the steps one command run reports: the server returns at
// most 500 spans per trace.
const maxSteps = 400

// maxStepFindings is the server's max_items for the finding lists.
const maxStepFindings = 64

// StepStatus is how a step ended.
type StepStatus string

const (
	// StepOK is a step that did its work, whatever it found.
	StepOK StepStatus = "ok"
	// StepSkipped is a step that had nothing to do or was left out.
	StepSkipped StepStatus = "skipped"
	// StepError is a step that could not finish.
	StepError StepStatus = "error"
)

func (s StepStatus) valid() bool {
	return s == StepOK || s == StepSkipped || s == StepError
}

// Step describes one step of a command, for RecordStep. Name, Reason and the
// findings must be fixed identifiers chosen in code, never user input: they
// are sent as they are, at every tier. Each must match
// ^[a-z0-9][a-z0-9._-]*$ and be at most 64 bytes.
type Step struct {
	// Name says which step it is, such as "jwt.alg_none".
	Name string
	// Status is how it ended. Anything but the StepStatus constants is sent
	// as StepError.
	Status StepStatus
	// Reason optionally says why it was skipped or failed, such as "timeout".
	Reason string
	// Start is when the step began. Zero means Duration before now.
	Start time.Time
	// Duration is how long it took.
	Duration time.Duration
	// Runs is how many times the step ran, skipped runs excluded, and
	// FailedRuns how many of those failed, for a step repeated over several
	// items and reported once. Zero Runs is not sent.
	Runs, FailedRuns int
	// Requests is how many network requests it sent. Zero is not sent.
	Requests int
	// Findings are what the step looked for and found, CleanFindings what it
	// looked for and did not find. At most 64 of each are sent.
	Findings, CleanFindings []string
}

// RecordStep records one step of the running command (a check of a scan, a
// phase of a build) as a cli.step.<name> span, child of the span RecordCommand
// emits when the command ends. Call it when the step is over, before
// RecordCommand.
//
// Report a step repeated over many items once, with Runs: at most 400 steps
// are recorded per command. An invalid Name drops the step, an invalid Reason
// or finding only itself. Steps are for commands that end; a long-running
// process uses RecordOperation. Accepted at every tier, and safe to call on a
// nil or disabled Client.
func (c *Client) RecordStep(ctx context.Context, s Step) {
	defer recoverGuard(nil)
	if !validIdentifier(s.Name) || !c.gate(TierAnonymous) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	run := c.currentRun(ctx)
	if run.steps.Add(1) > maxSteps {
		return
	}
	if !s.Status.valid() {
		s.Status = StepError
	}
	s.Duration = max(s.Duration, 0)
	if s.Start.IsZero() {
		s.Start = time.Now().Add(-s.Duration)
	}

	attrs := []attribute.KeyValue{
		c.tierAttr(),
		attribute.String(AttrStepName, s.Name),
		attribute.String(AttrStepStatus, string(s.Status)),
	}
	if validIdentifier(s.Reason) {
		attrs = append(attrs, attribute.String(AttrStepReason, s.Reason))
	}
	if s.Runs > 0 {
		attrs = append(attrs, attribute.Int(AttrStepRuns, s.Runs))
	}
	if s.FailedRuns > 0 {
		attrs = append(attrs, attribute.Int(AttrStepFailedRuns, s.FailedRuns))
	}
	if s.Requests > 0 {
		attrs = append(attrs, attribute.Int(AttrStepRequests, s.Requests))
	}
	if ids := validIdentifiers(s.Findings); len(ids) > 0 {
		attrs = append(attrs, attribute.StringSlice(AttrStepFindings, ids))
	}
	if ids := validIdentifiers(s.CleanFindings); len(ids) > 0 {
		attrs = append(attrs, attribute.StringSlice(AttrStepCleanFindings, ids))
	}

	c.dispatch(func() {
		_, span := c.tracer.Start(trace.ContextWithRemoteSpanContext(ctx, run.span), SpanStepPrefix+s.Name,
			trace.WithTimestamp(s.Start),
			trace.WithAttributes(attrs...),
		)
		switch s.Status {
		case StepOK:
			span.SetStatus(codes.Ok, "")
		case StepError:
			span.SetStatus(codes.Error, "")
		}
		span.End(trace.WithTimestamp(s.Start.Add(s.Duration)))
	})
}

// validIdentifiers returns the valid identifiers of ids, at most
// maxStepFindings of them.
func validIdentifiers(ids []string) []string {
	var out []string
	for _, id := range ids {
		if len(out) == maxStepFindings {
			break
		}
		if validIdentifier(id) {
			out = append(out, id)
		}
	}
	return out
}
