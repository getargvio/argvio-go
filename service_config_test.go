package argvio

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
)

func TestServiceSettings(t *testing.T) {
	fastHeartbeats(t)
	c, srv := newTestClient(t, TierBasic)
	ctx := context.Background()
	settings := map[string]string{
		"storage": "postgres",
		"tls":     "on",
		"url":     "https://db.internal:5432", // invalid value: dropped
		"Bad Key": "on",                       // invalid key: dropped
	}
	svc := c.StartService(ctx, "testcli serve", WithSettings(settings))
	defer svc.Stop(ctx, StopShutdown, 0)

	recs := logRecords(srv, EventServiceConfig)
	if len(recs) != 1 {
		t.Fatalf("got %d config events right after StartService, want 1 (flushed)", len(recs))
	}
	rec := recs[0]
	if attrOf(rec, AttrSettingPrefix+"storage").GetStringValue() != "postgres" || attrOf(rec, AttrSettingPrefix+"tls").GetStringValue() != "on" {
		t.Errorf("settings missing: %v", rec.GetAttributes())
	}
	for _, kv := range rec.GetAttributes() {
		if strings.Contains(kv.GetKey(), "url") || strings.Contains(kv.GetKey(), "Bad") {
			t.Errorf("invalid setting sent: %s", kv.GetKey())
		}
	}
	if attrOf(rec, AttrSessionID) == nil || attrOf(rec, AttrCommandName).GetStringValue() != "serve" {
		t.Error("config event must carry the session id and command")
	}
	if attrOf(rec, AttrServiceHeartbeatInterval) != nil {
		t.Error("the server doesn't allow the interval on cli.service.config")
	}

	many := map[string]string{}
	for i := 0; i < maxSettings+8; i++ {
		many[fmt.Sprintf("k%02d", i)] = "on"
	}
	svc.ReportSettings(ctx, many)
	recs = logRecords(srv, EventServiceConfig)
	if len(recs) != 2 {
		t.Fatalf("got %d config events, want 2", len(recs))
	}
	n := 0
	for _, kv := range recs[1].GetAttributes() {
		if strings.HasPrefix(kv.GetKey(), AttrSettingPrefix) {
			n++
		}
	}
	if n != maxSettings || attrOf(recs[1], AttrSettingPrefix+fmt.Sprintf("k%02d", maxSettings)) != nil {
		t.Errorf("sent %d settings, want the first %d by key", n, maxSettings)
	}
	var nilSvc *Service
	nilSvc.ReportSettings(ctx, many)
}

func TestServiceGauges(t *testing.T) {
	fastHeartbeats(t)
	c, srv := newTestClient(t, TierAnonymous)
	var conns atomic.Int64
	conns.Store(7)
	svc := c.StartService(context.Background(), "testcli serve",
		WithGauge("conns.open", func() float64 { return float64(conns.Load()) }),
		WithGauge("queue.bytes", func() float64 { return 1024 }, WithUnit(UnitBytes)),
		WithGauge("broken", func() float64 { panic("no") }),
		WithGauge("nan", func() float64 { return math.NaN() }),
	)
	waitFor(t, "two heartbeats", func() bool { return len(logRecords(srv, EventServiceHeartbeat)) >= 2 })
	svc.Stop(context.Background(), StopShutdown, 0)

	got := map[string]uint64{}
	units := map[string]string{}
	for _, p := range valuePoints(srv) {
		got[p.name] += p.count
		units[p.name] = p.unit
	}
	if got["conns.open"] < 2 || got["queue.bytes"] < 2 {
		t.Errorf("gauge samples = %v, want one per heartbeat", got)
	}
	if units["queue.bytes"] != "By" || units["conns.open"] != "1" {
		t.Errorf("units = %v", units)
	}
	if got["broken"] != 0 || got["nan"] != 0 {
		t.Errorf("a panicking or NaN gauge must be skipped: %v", got)
	}
}
