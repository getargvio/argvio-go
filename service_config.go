package argvio

import (
	"context"
	"math"
	"sort"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
)

// EventServiceConfig is the settings snapshot of a long-running command,
// and AttrSettingPrefix starts each of its settings: "cli.setting.storage".
const (
	EventServiceConfig = "cli.service.config"
	AttrSettingPrefix  = "cli.setting."
)

// maxSettings is how many settings one snapshot carries; the server keeps
// no more.
const maxSettings = 32

// WithSettings sends settings as the service's configuration snapshot right
// after it starts. See Service.ReportSettings for the rules.
func WithSettings(settings map[string]string) ServiceOption {
	return func(c *serviceConfig) { c.settings = settings }
}

// gauge is one reading sampled at every heartbeat.
type gauge struct {
	value *Value
	read  func() float64
}

// WithGauge samples read at every heartbeat and records the reading as a
// cli.value data point named name, for a quantity that changes over a
// service's life: open connections, queue depth, items watched. The server
// then reports its distribution (percentiles, mean) and reach like any
// Client.Value. opts may set the unit (WithUnit); dimensions are not
// supported here. name follows the Client.Value rules: a fixed identifier
// from code. A reading that is negative, NaN or infinite is skipped, and so
// is one whose read panics.
func WithGauge(name string, read func() float64, opts ...MetricOption) ServiceOption {
	return func(c *serviceConfig) {
		if read != nil {
			c.gauges = append(c.gauges, pendingGauge{name: name, read: read, opts: opts})
		}
	}
}

type pendingGauge struct {
	name string
	read func() float64
	opts []MetricOption
}

// ReportSettings sends a snapshot of the service's settings as
// cli.service.config, for example after a configuration reload (pass the
// first one to StartService with WithSettings). The server keeps the latest
// snapshot of each run and reports how many runs use each value.
//
// # WARNING: keys and values are sent as-is, at every tier
//
// Each entry becomes the attribute cli.setting.<key>. Keys and values must
// be fixed identifiers chosen in the product's code, matching
// ^[a-z0-9][a-z0-9._-]*$ (64 bytes at most): a backend name ("postgres"),
// "on"/"off", a mode. Never a path, a host, a URL, a port, a size the user
// typed or a secret, even reduced to that format. An invalid key or value
// is dropped (the rest is sent), and past 32 settings, in key order, the
// rest are dropped. Safe on a nil Service.
func (s *Service) ReportSettings(ctx context.Context, settings map[string]string) {
	if s == nil || s.c == nil {
		return
	}
	defer recoverGuard(nil)
	c := s.c
	if !c.enabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	attrs := append([]attribute.KeyValue{attribute.String(AttrCommandName, s.command)}, settingAttrs(settings)...)
	sessionID := c.ensureSessionID()
	c.dispatch(func() {
		c.emitEventNow(ctx, EventServiceConfig, otellog.SeverityInfo1, append(attrs, c.identityAttrs(sessionID)...)...)
	})
	s.flush(ctx)
}

// settingAttrs turns settings into cli.setting.* attributes: valid entries
// only, the first maxSettings in key order.
func settingAttrs(settings map[string]string) []attribute.KeyValue {
	keys := make([]string, 0, len(settings))
	for k, v := range settings {
		if validIdentifier(k) && validIdentifier(v) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > maxSettings {
		keys = keys[:maxSettings]
	}
	attrs := make([]attribute.KeyValue, 0, len(keys))
	for _, k := range keys {
		attrs = append(attrs, attribute.String(AttrSettingPrefix+k, settings[k]))
	}
	return attrs
}

// sampleGauges records the current reading of every gauge.
func (s *Service) sampleGauges(ctx context.Context) {
	for _, g := range s.gauges {
		v, ok := readGauge(g.read)
		if ok {
			g.value.Record(ctx, v)
		}
	}
}

func readGauge(read func() float64) (v float64, ok bool) {
	defer func() {
		if recover() != nil {
			v, ok = 0, false
		}
	}()
	v = read()
	return v, v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
}
