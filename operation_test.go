package argvio

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/getargvio/argvio-go/internal/fakeotlp"
)

type opPoint struct {
	name, kind, outcome string
	installID           bool
	count               uint64
	sum                 float64
}

// operationPoints sums every exported cli.operation.duration point by name,
// kind and outcome.
func operationPoints(srv *fakeotlp.Server) map[string]opPoint {
	out := map[string]opPoint{}
	for _, rm := range srv.Metrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				if m.GetName() != MetricOperationDuration {
					continue
				}
				for _, dp := range m.GetHistogram().GetDataPoints() {
					a := dp.GetAttributes()
					p := opPoint{
						name:      fakeotlp.Attr(a, AttrOperationName).GetStringValue(),
						kind:      fakeotlp.Attr(a, AttrOperationKind).GetStringValue(),
						outcome:   fakeotlp.Attr(a, AttrOperationOutcome).GetStringValue(),
						installID: fakeotlp.Attr(a, AttrInstallID) != nil,
					}
					k := p.name + "|" + p.kind + "|" + p.outcome
					p.count = out[k].count + dp.GetCount()
					p.sum = out[k].sum + dp.GetSum()
					out[k] = p
				}
			}
		}
	}
	return out
}

func TestRecordOperation(t *testing.T) {
	c, srv := newTestClient(t, TierAnonymous)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		c.RecordOperation(ctx, "GET /users/{id}", OperationHTTP, OutcomeOK, 20*time.Millisecond)
	}
	c.RecordOperation(ctx, "GET /users/{id}", OperationHTTP, OutcomeServerError, time.Second)
	c.RecordOperation(ctx, "job.reindex", "bogus", "bogus", -time.Second)
	c.RecordOperation(ctx, "/users?id=42", OperationHTTP, OutcomeOK, time.Millisecond) // fails the pattern
	flush(t, c)

	got := operationPoints(srv)
	if p := got["GET /users/{id}|http|ok"]; p.count != 3 || p.sum < 59 || p.sum > 61 || p.installID {
		t.Errorf("ok point = %+v, want 3 calls, 60 ms, no install id at anonymous", p)
	}
	if got["GET /users/{id}|http|server_error"].count != 1 {
		t.Errorf("server error point missing: %v", got)
	}
	if p := got["job.reindex|other|server_error"]; p.count != 1 || p.sum != 0 {
		t.Errorf("invalid kind/outcome/duration = %+v, want other, server_error, 0", p)
	}
	if len(got) != 3 {
		t.Errorf("points = %v, want 3 (the invalid name dropped)", got)
	}
}

func TestRecordOperationCapsNames(t *testing.T) {
	c, srv := newTestClient(t, TierBasic)
	ctx := context.Background()
	for i := 0; i < maxOperationNames+5; i++ {
		c.RecordOperation(ctx, fmt.Sprintf("job.n%d", i), OperationJob, OutcomeOK, time.Millisecond)
	}
	c.RecordOperation(ctx, "job.n0", OperationJob, OutcomeOK, time.Millisecond) // known: kept
	flush(t, c)
	got := operationPoints(srv)
	if got["other|job|ok"].count != 5 {
		t.Errorf("other = %d, want the 5 names past the cap", got["other|job|ok"].count)
	}
	if got["job.n0|job|ok"].count != 2 {
		t.Errorf("a name seen before the cap must stay itself, got %d", got["job.n0|job|ok"].count)
	}
	if len(got) != maxOperationNames+1 {
		t.Errorf("%d distinct points, want %d", len(got), maxOperationNames+1)
	}
}

func TestOutcomeForHTTPStatus(t *testing.T) {
	for code, want := range map[int]Outcome{200: OutcomeOK, 304: OutcomeOK, 404: OutcomeClientError, 503: OutcomeServerError} {
		if got := OutcomeForHTTPStatus(code); got != want {
			t.Errorf("%d: %s, want %s", code, got, want)
		}
	}
}
