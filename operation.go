package argvio

import (
	"context"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// The operation metric of long-running processes and its attributes, from
// the server's allowlist.
const (
	MetricOperationDuration = "cli.operation.duration" // milliseconds

	AttrOperationName    = "cli.operation.name"
	AttrOperationKind    = "cli.operation.kind"
	AttrOperationOutcome = "cli.operation.outcome"
)

// OperationKind is what kind of operation a name refers to.
type OperationKind string

const (
	OperationHTTP  OperationKind = "http"
	OperationGRPC  OperationKind = "grpc"
	OperationRPC   OperationKind = "rpc"
	OperationJob   OperationKind = "job"
	OperationEvent OperationKind = "event"
	OperationOther OperationKind = "other"
)

func (k OperationKind) valid() bool {
	switch k {
	case OperationHTTP, OperationGRPC, OperationRPC, OperationJob, OperationEvent, OperationOther:
		return true
	}
	return false
}

// Outcome is how an operation ended.
type Outcome string

const (
	// OutcomeOK is a success.
	OutcomeOK Outcome = "ok"
	// OutcomeClientError is a failure the caller caused (an HTTP 4xx, a
	// gRPC InvalidArgument).
	OutcomeClientError Outcome = "client_error"
	// OutcomeServerError is a failure on the process's side (an HTTP 5xx, a
	// gRPC Internal).
	OutcomeServerError Outcome = "server_error"
	// OutcomeCanceled is a caller that gave up first.
	OutcomeCanceled Outcome = "canceled"
)

func (o Outcome) valid() bool {
	switch o {
	case OutcomeOK, OutcomeClientError, OutcomeServerError, OutcomeCanceled:
		return true
	}
	return false
}

// OutcomeForHTTPStatus maps an HTTP status code to an Outcome: 5xx is a
// server error, 4xx a client error, anything else a success.
func OutcomeForHTTPStatus(code int) Outcome {
	switch {
	case code >= 500:
		return OutcomeServerError
	case code >= 400:
		return OutcomeClientError
	default:
		return OutcomeOK
	}
}

// Names the operation recorder stands in for what it can't send.
const (
	// OperationUnmatched names requests that matched no route.
	OperationUnmatched = "unmatched"
	// OperationOtherName is what new names are recorded as once a process
	// has used maxOperationNames distinct ones.
	OperationOtherName = "other"
)

// maxOperationNames caps the distinct operation names one Client records,
// so a product that sends raw paths by mistake can't grow memory and the
// export without bound. The server applies its own cap per tenant.
const maxOperationNames = 200

// maxOperationNameLength is the server's max_length for cli.operation.name.
const maxOperationNameLength = 128

// operationNamePattern is the server's pattern for cli.operation.name.
var operationNamePattern = regexp.MustCompile(`^[A-Za-z0-9/][A-Za-z0-9 ._/{}:*-]*$`)

// operationNames tracks the distinct names a Client has recorded.
type operationNames struct {
	seen  sync.Map // string -> struct{}
	count atomic.Int64
}

// admit returns the name to record: name itself while there is room or if
// it was seen before, OperationOtherName past the cap.
func (n *operationNames) admit(name string) string {
	if _, ok := n.seen.Load(name); ok {
		return name
	}
	if n.count.Add(1) > maxOperationNames {
		n.count.Add(-1)
		return OperationOtherName
	}
	if _, loaded := n.seen.LoadOrStore(name, struct{}{}); loaded {
		n.count.Add(-1)
	}
	return name
}

// RecordOperation records one operation a long-running process handled: an
// HTTP route, an RPC method, a job. Calls are aggregated per name, kind,
// outcome and command into a histogram of their durations (the cli.measure
// bucket bounds, in milliseconds), exported periodically, so one call per
// request is cheap and never produces one record per request. The httpsdk
// and grpcsdk packages call it for you.
//
// # Names are templates
//
// name must be a template from the product's code or router, never a
// concrete value: "GET /users/{id}", "/pkg.Service/Method",
// "textDocument/hover", "job.reindex" — not "/users/42" or a query string.
// Operations are accepted at the anonymous tier, so this matters as much as
// for counters. The SDK does not scrub names: it drops a call whose name
// doesn't match ^[A-Za-z0-9/][A-Za-z0-9 ._/{}:*-]*$ or is longer than 128
// bytes, and once the Client has recorded 200 distinct names it records new
// ones as "other". The server also stores a name with a segment that looks
// like an identifier (all digits, a UUID, a long hex string) as "other".
//
// An invalid kind is sent as OperationOther and an invalid outcome as
// OutcomeServerError; a negative d counts as 0. At TierBasic and above the
// data point carries the install ID, so the server can count the installs
// using each operation. Safe to call on a nil or disabled Client.
func (c *Client) RecordOperation(ctx context.Context, name string, kind OperationKind, outcome Outcome, d time.Duration) {
	defer recoverGuard(nil)
	if len(name) > maxOperationNameLength || !operationNamePattern.MatchString(name) ||
		!c.gate(TierAnonymous) || c.operation == nil {
		return
	}
	if !kind.valid() {
		kind = OperationOther
	}
	if !outcome.valid() {
		outcome = OutcomeServerError
	}
	if d < 0 {
		d = 0
	}
	attrs := make([]attribute.KeyValue, 0, 6)
	attrs = append(attrs, c.tierAttr(),
		attribute.String(AttrOperationName, c.operationNames.admit(name)),
		attribute.String(AttrOperationKind, string(kind)),
		attribute.String(AttrOperationOutcome, string(outcome)),
	)
	attrs = append(attrs, c.metricInstallAttrs()...)
	if p := c.currentCommand.Load(); p != nil {
		attrs = append(attrs, attribute.String(AttrCommandName, *p))
	}
	c.operation.Record(ctx, float64(d)/float64(time.Millisecond), metric.WithAttributes(attrs...))
}
