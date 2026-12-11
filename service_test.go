package argvio

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/getargvio/argvio-go/internal/fakeotlp"
)

// fastHeartbeats lets heartbeats run every few milliseconds for a test.
func fastHeartbeats(t *testing.T) {
	t.Helper()
	prevDef, prevMin := defaultHeartbeatInterval, minHeartbeatInterval
	defaultHeartbeatInterval, minHeartbeatInterval = 20*time.Millisecond, time.Millisecond
	t.Cleanup(func() { defaultHeartbeatInterval, minHeartbeatInterval = prevDef, prevMin })
}

func logRecords(srv *fakeotlp.Server, event string) []*logspb.LogRecord {
	var out []*logspb.LogRecord
	for _, rl := range srv.Logs() {
		for _, sl := range rl.GetScopeLogs() {
			for _, rec := range sl.GetLogRecords() {
				if rec.GetEventName() == event {
					out = append(out, rec)
				}
			}
		}
	}
	return out
}

func attrOf(rec *logspb.LogRecord, key string) *commonpb.AnyValue {
	return fakeotlp.Attr(rec.GetAttributes(), key)
}

// waitFor polls until cond holds, without flushing: lifecycle events must
// arrive on their own.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestServiceLifecycle(t *testing.T) {
	fastHeartbeats(t)
	c, srv := newTestClient(t, TierBasic)
	ctx := context.Background()

	svc := c.StartService(ctx, "testcli serve", WithDeploymentKind(DeploymentKubernetes))
	waitFor(t, "the start event", func() bool { return len(logRecords(srv, EventServiceStarted)) == 1 })
	started := logRecords(srv, EventServiceStarted)[0]
	if got := attrOf(started, AttrCommandName).GetStringValue(); got != "serve" {
		t.Errorf("command = %q, want serve", got)
	}
	if got := attrOf(started, AttrDeploymentKind).GetStringValue(); got != "kubernetes" {
		t.Errorf("deployment = %q", got)
	}
	if got := attrOf(started, AttrServiceHeartbeatInterval).GetIntValue(); got != 20 {
		t.Errorf("interval = %d ms, want 20", got)
	}
	if attrOf(started, AttrSessionID) == nil || attrOf(started, AttrInstallID) == nil {
		t.Error("basic tier: the start event should carry the session and install ids")
	}
	if len(logRecords(srv, EventSessionStarted)) != 1 {
		t.Error("StartService should record the session start")
	}

	waitFor(t, "two heartbeats", func() bool { return len(logRecords(srv, EventServiceHeartbeat)) >= 2 })
	hb := logRecords(srv, EventServiceHeartbeat)[0]
	if attrOf(hb, AttrServiceUptimeMs) == nil {
		t.Error("heartbeat without uptime")
	}
	if attrOf(hb, AttrSessionID).GetStringValue() != attrOf(started, AttrSessionID).GetStringValue() {
		t.Error("heartbeat and start must share the session id")
	}

	svc.Stop(ctx, StopShutdown, 0)
	stopped := logRecords(srv, EventServiceStopped)
	if len(stopped) != 1 {
		t.Fatalf("got %d stop events right after Stop, want 1 (Stop flushes)", len(stopped))
	}
	if got := attrOf(stopped[0], AttrServiceStopReason).GetStringValue(); got != "shutdown" {
		t.Errorf("reason = %q", got)
	}
	if got := attrOf(stopped[0], AttrExitCode).GetIntValue(); got != 0 {
		t.Errorf("exit code = %d", got)
	}

	// Stopped: no more heartbeats, and a second Stop does nothing.
	n := len(logRecords(srv, EventServiceHeartbeat))
	svc.Stop(ctx, StopError, 1)
	time.Sleep(80 * time.Millisecond)
	flush(t, c)
	if len(logRecords(srv, EventServiceHeartbeat)) != n || len(logRecords(srv, EventServiceStopped)) != 1 {
		t.Error("heartbeats or stops continued after Stop")
	}
	if srv.Span(SpanCommandPrefix+"serve") != nil {
		t.Error("a service run must not produce a command span")
	}
}

func TestServiceAnonymousCarriesNoIdentifiers(t *testing.T) {
	fastHeartbeats(t)
	c, srv := newTestClient(t, TierAnonymous)
	svc := c.StartService(context.Background(), "testcli serve")
	waitFor(t, "a heartbeat", func() bool { return len(logRecords(srv, EventServiceHeartbeat)) >= 1 })
	svc.Stop(context.Background(), "bogus", 3)
	for _, ev := range []string{EventServiceStarted, EventServiceHeartbeat, EventServiceStopped} {
		for _, rec := range logRecords(srv, ev) {
			for _, k := range []string{AttrSessionID, AttrInstallID, AttrRSSBytes, AttrPeakRSSBytes, AttrCPUTimeMs} {
				if attrOf(rec, k) != nil {
					t.Errorf("%s carries %s at anonymous tier", ev, k)
				}
			}
		}
	}
	if got := attrOf(logRecords(srv, EventServiceStopped)[0], AttrServiceStopReason).GetStringValue(); got != "other" {
		t.Errorf("an invalid reason is sent as %q, want other", got)
	}
}

// switchableProvider resolves to whatever tier the test sets.
type switchableProvider struct{ tier chan Tier }

func (p switchableProvider) Resolve(context.Context) (Tier, error) {
	t := <-p.tier
	p.tier <- t
	return t, nil
}

func TestServiceRechecksConsent(t *testing.T) {
	fastHeartbeats(t)
	p := switchableProvider{tier: make(chan Tier, 1)}
	p.tier <- TierBasic
	c, srv := newTestClient(t, TierBasic, WithConsentProvider(p))
	if c.Tier() != TierBasic {
		t.Fatalf("tier = %v", c.Tier())
	}
	svc := c.StartService(context.Background(), "testcli serve")
	defer svc.Stop(context.Background(), StopShutdown, 0)

	<-p.tier
	p.tier <- TierAnonymous // the user opts down while the server runs
	waitFor(t, "the lower tier", func() bool { return c.Tier() == TierAnonymous })
	srv.Reset()
	waitFor(t, "a heartbeat at the new tier", func() bool { return len(logRecords(srv, EventServiceHeartbeat)) >= 1 })
	if attrOf(logRecords(srv, EventServiceHeartbeat)[0], AttrSessionID) != nil {
		t.Error("after opting down, heartbeats must not carry the session id")
	}

	<-p.tier
	p.tier <- TierOptIn // raising takes a restart
	time.Sleep(60 * time.Millisecond)
	if c.Tier() != TierAnonymous {
		t.Errorf("tier rose to %v mid-process", c.Tier())
	}
}

func TestServiceOnDisabledClient(t *testing.T) {
	var c *Client
	svc := c.StartService(context.Background(), "x")
	svc.Stop(context.Background(), StopShutdown, 0)
	if svc.Uptime() != 0 {
		t.Error("no-op service has an uptime")
	}
	var nilSvc *Service
	nilSvc.Stop(context.Background(), StopShutdown, 0)
	if ServiceFromContext(ContextWithService(context.Background(), svc)) != svc {
		t.Error("context round trip")
	}
}

func TestServiceHeartbeatsEndWithClient(t *testing.T) {
	fastHeartbeats(t)
	c, _ := newTestClient(t, TierBasic)
	svc := c.StartService(context.Background(), "testcli serve")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.Shutdown(ctx)
	done := make(chan struct{})
	go func() { svc.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the heartbeat goroutine outlived the client")
	}
}

func TestStopReasonFor(t *testing.T) {
	for err, want := range map[error]StopReason{
		nil:              StopShutdown,
		context.Canceled: StopShutdown,
		fmt.Errorf("serve: %w", context.Canceled): StopShutdown,
		errors.New("bind: address in use"):        StopError,
	} {
		if got := StopReasonFor(err); got != want {
			t.Errorf("StopReasonFor(%v) = %s, want %s", err, got, want)
		}
	}
}

func TestDetectDeployment(t *testing.T) {
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	none := func(string) bool { return false }
	for name, tc := range map[string]struct {
		env    map[string]string
		exists func(string) bool
		want   DeploymentKind
	}{
		"kubernetes": {map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1"}, none, DeploymentKubernetes},
		"docker":     {nil, func(p string) bool { return p == "/.dockerenv" }, DeploymentContainer},
		"podman":     {map[string]string{"container": "podman"}, none, DeploymentContainer},
		"terminal":   {map[string]string{"JOURNAL_STREAM": "8:12345"}, none, DeploymentUnmanaged},
	} {
		if got := detectDeployment(env(tc.env), tc.exists); got != tc.want {
			t.Errorf("%s: got %s, want %s", name, got, tc.want)
		}
	}
}

func TestInstallIDFromEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "install-id")
	t.Setenv(InstallIDEnvVar, "6F1C2E5A-0B7D-4C3E-9A8B-1D2E3F4A5B6C")
	if got := loadOrCreateInstallID(path); got != "6f1c2e5a-0b7d-4c3e-9a8b-1d2e3f4a5b6c" {
		t.Errorf("install id = %q, want the variable's, lowercased", got)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("the variable's id must not be written to disk")
	}
	if got := loadOrCreateInstallID(""); got != "" {
		t.Errorf("install ids turned off, got %q", got)
	}
	t.Setenv(InstallIDEnvVar, "my-hostname")
	if got := loadOrCreateInstallID(path); !validInstallID(got) || got == "my-hostname" {
		t.Errorf("an invalid variable must be ignored, got %q", got)
	}
}

func TestMetricsAreDelta(t *testing.T) {
	c, srv := newTestClient(t, TierAnonymous)
	ctx := context.Background()
	c.RecordCounter(ctx, "things", 2)
	c.RecordDuration(ctx, "step", time.Second)
	flush(t, c)
	c.RecordCounter(ctx, "things", 3)
	flush(t, c)
	var sums []int64
	for _, rm := range srv.Metrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				switch m.GetName() {
				case MetricCounter:
					if m.GetSum().GetAggregationTemporality() != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA {
						t.Errorf("%s temporality = %v", m.GetName(), m.GetSum().GetAggregationTemporality())
					}
					for _, dp := range m.GetSum().GetDataPoints() {
						sums = append(sums, dp.GetAsInt())
					}
				case MetricMeasure:
					if m.GetHistogram().GetAggregationTemporality() != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA {
						t.Errorf("%s temporality = %v", m.GetName(), m.GetHistogram().GetAggregationTemporality())
					}
				}
			}
		}
	}
	if len(sums) != 2 || sums[0] != 2 || sums[1] != 3 {
		t.Errorf("counter exports = %v, want 2 then 3 (deltas, not a running total)", sums)
	}
}
