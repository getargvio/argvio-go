package argvio

import (
	"bytes"
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/getargvio/argvio-go/internal/fakeotlp"
)

func stringList(kvs []*commonpb.KeyValue, key string) []string {
	var out []string
	for _, v := range fakeotlp.Attr(kvs, key).GetArrayValue().GetValues() {
		out = append(out, v.GetStringValue())
	}
	return out
}

func countSpans(srv *fakeotlp.Server) int {
	n := 0
	for _, rs := range srv.Traces() {
		for _, ss := range rs.GetScopeSpans() {
			n += len(ss.GetSpans())
		}
	}
	return n
}

func TestRecordStepIsNestedUnderTheCommand(t *testing.T) {
	c, srv := newTestClient(t, TierAnonymous)
	ctx := context.Background()
	start := time.Now().Add(-time.Second)

	c.RecordCommandInvocation(ctx, "testcli scan", nil)
	c.RecordStep(ctx, Step{
		Name: "jwt.alg_none", Status: StepOK, Start: start, Duration: 300 * time.Millisecond,
		Runs: 4, FailedRuns: 1, Requests: 9,
		Findings: []string{"jwt-alg-none", "https://target.example"}, CleanFindings: []string{"cors"},
	})
	c.RecordStep(ctx, Step{Name: "tls", Status: StepError, Reason: "timeout"})
	c.RecordStep(ctx, Step{Name: "graphql", Status: StepSkipped, Reason: "Not An Identifier"})
	c.RecordCommand(ctx, CommandResult{Path: "testcli scan", Duration: time.Second})
	c.RecordCommandInvocation(ctx, "testcli other", nil)
	c.RecordStep(ctx, Step{Name: "later", Status: StepOK})
	c.RecordCommand(ctx, CommandResult{Path: "testcli other"})
	flush(t, c)

	command := srv.Span("cli.command.scan")
	step := srv.Span("cli.step.jwt.alg_none")
	if command == nil || step == nil {
		t.Fatal("expected a command span and a step span")
	}
	if len(command.GetParentSpanId()) != 0 {
		t.Error("the command span should be the root")
	}
	for _, name := range []string{"cli.step.jwt.alg_none", "cli.step.tls", "cli.step.graphql"} {
		s := srv.Span(name)
		if !bytes.Equal(s.GetTraceId(), command.GetTraceId()) || !bytes.Equal(s.GetParentSpanId(), command.GetSpanId()) {
			t.Errorf("%s is not a child of the command span", name)
		}
	}
	other, later := srv.Span("cli.command.other"), srv.Span("cli.step.later")
	if bytes.Equal(other.GetTraceId(), command.GetTraceId()) || !bytes.Equal(later.GetParentSpanId(), other.GetSpanId()) {
		t.Error("each command should have its own trace and steps")
	}

	attrs := step.GetAttributes()
	for key, want := range map[string]int64{AttrStepRuns: 4, AttrStepFailedRuns: 1, AttrStepRequests: 9} {
		if got := fakeotlp.Attr(attrs, key).GetIntValue(); got != want {
			t.Errorf("%s = %d, want %d", key, got, want)
		}
	}
	if got := stringList(attrs, AttrStepFindings); !slices.Equal(got, []string{"jwt-alg-none"}) {
		t.Errorf("findings = %v, want the valid identifier only", got)
	}
	if got := stringList(attrs, AttrStepCleanFindings); !slices.Equal(got, []string{"cors"}) {
		t.Errorf("clean findings = %v", got)
	}
	if got := step.GetEndTimeUnixNano() - step.GetStartTimeUnixNano(); got != uint64(300*time.Millisecond) {
		t.Errorf("step lasted %d ns, want 300ms", got)
	}
	failed := srv.Span("cli.step.tls")
	if failed.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR || fakeotlp.Attr(failed.GetAttributes(), AttrStepReason).GetStringValue() != "timeout" {
		t.Errorf("failed step = %v", failed)
	}
	if fakeotlp.Attr(srv.Span("cli.step.graphql").GetAttributes(), AttrStepReason) != nil {
		t.Error("an invalid reason should be dropped")
	}
}

// A host CLI with its own tracing keeps the command, and its steps, in the
// trace of its span.
func TestRecordStepJoinsTheHostTrace(t *testing.T) {
	c, srv := newTestClient(t, TierAnonymous)
	host := newRun(context.Background()).span
	ctx := trace.ContextWithSpanContext(context.Background(), host)

	c.RecordCommandInvocation(ctx, "testcli scan", nil)
	c.RecordStep(ctx, Step{Name: "one", Status: StepOK})
	c.RecordCommand(ctx, CommandResult{Path: "testcli scan"})
	flush(t, c)

	command, step := srv.Span("cli.command.scan"), srv.Span("cli.step.one")
	hostTrace, hostSpan := host.TraceID(), host.SpanID()
	if !bytes.Equal(command.GetTraceId(), hostTrace[:]) || !bytes.Equal(command.GetParentSpanId(), hostSpan[:]) {
		t.Error("the command span should be a child of the host's span")
	}
	if !bytes.Equal(step.GetTraceId(), hostTrace[:]) || !bytes.Equal(step.GetParentSpanId(), command.GetSpanId()) {
		t.Error("the step span should be a child of the command span")
	}
}

func TestRecordStepIsBounded(t *testing.T) {
	c, srv := newTestClient(t, TierAnonymous)
	ctx := context.Background()
	c.RecordStep(ctx, Step{Name: "GET /users/42", Status: StepOK})
	for i := range maxSteps + 50 {
		c.RecordStep(ctx, Step{Name: "s" + strconv.Itoa(i), Status: StepOK})
	}
	flush(t, c)
	if got := countSpans(srv); got != maxSteps {
		t.Errorf("got %d step spans, want %d", got, maxSteps)
	}

	var none *Client
	none.RecordStep(ctx, Step{Name: "x"})
	(&Client{}).RecordStep(ctx, Step{Name: "x"})
}

func TestCommandSpanFlagDefaults(t *testing.T) {
	for _, tier := range []Tier{TierAnonymous, TierBasic} {
		c, srv := newTestClient(t, tier)
		c.RecordCommand(context.Background(), CommandResult{Path: "testcli scan", DefaultFlagNames: []string{"budget", "rate"}})
		flush(t, c)
		got := stringList(srv.Span("cli.command.scan").GetAttributes(), AttrFlagDefaults)
		if want := tier == TierBasic; (len(got) == 2) != want {
			t.Errorf("tier %v: default flags = %v", tier, got)
		}
	}
}

// The events of a command carry its trace, including an error recorded once
// it is over; what comes with the next command doesn't.
func TestCommandEventsCarryItsTrace(t *testing.T) {
	c, srv := newTestClient(t, TierBasic)
	ctx := context.Background()
	c.RecordSessionStart(ctx)
	c.RecordCommandInvocation(ctx, "testcli scan", nil)
	c.RecordFeatureActivated(ctx, "scan.budget")
	c.RecordCommand(ctx, CommandResult{Path: "testcli scan", ExitCode: 1})
	c.RecordError(ctx, "testcli scan", ErrorCategoryNetwork)
	c.RecordStep(ctx, Step{Name: "next", Status: StepOK})
	flush(t, c)

	command := srv.Span("cli.command.scan")
	for _, name := range []string{EventCommandInvoked, EventFeatureActivated, EventCommandCompleted, EventErrorRaised} {
		rec := srv.LogRecord(name)
		if !bytes.Equal(rec.GetTraceId(), command.GetTraceId()) || !bytes.Equal(rec.GetSpanId(), command.GetSpanId()) {
			t.Errorf("%s does not carry the command's trace and span", name)
		}
	}
	if len(srv.LogRecord(EventSessionStarted).GetTraceId()) != 0 {
		t.Error("the session is not part of a command")
	}
	if bytes.Equal(srv.Span("cli.step.next").GetTraceId(), command.GetTraceId()) {
		t.Error("a step recorded after the command should not join it")
	}
}
