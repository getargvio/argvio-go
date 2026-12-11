package argvio

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
)

// Lifecycle events and attributes of a long-running command (serve, a
// daemon, a watcher), from the server's allowlist.
const (
	EventServiceStarted   = "cli.service.started"
	EventServiceHeartbeat = "cli.service.heartbeat"
	EventServiceStopped   = "cli.service.stopped"

	AttrServiceUptimeMs          = "cli.service.uptime_ms"
	AttrServiceHeartbeatInterval = "cli.service.heartbeat_interval_ms"
	AttrServiceStopReason        = "cli.service.stop_reason"
	AttrDeploymentKind           = "cli.deployment.kind"
	AttrRSSBytes                 = "cli.process.rss_bytes" // TierBasic+, bytes
)

// StopReason is why a long-running command ended, sent on
// cli.service.stopped. The values are the server's cli.service.stop_reason
// enum.
type StopReason string

const (
	// StopShutdown is a graceful stop: a signal, an API call, the end of
	// the work it was started for.
	StopShutdown StopReason = "shutdown"
	// StopError is a stop on an error the command returned.
	StopError StopReason = "error"
	// StopPanic is a crash the process could still report.
	StopPanic StopReason = "panic"
	// StopIdle is a stop the process chose for lack of work.
	StopIdle StopReason = "idle"
	// StopUpgrade is a restart into a new version.
	StopUpgrade StopReason = "upgrade"
	// StopOther is any other reason.
	StopOther StopReason = "other"
)

func (r StopReason) valid() bool {
	switch r {
	case StopShutdown, StopError, StopPanic, StopIdle, StopUpgrade, StopOther:
		return true
	}
	return false
}

// StopReasonFor maps the error a long-running command returned to a stop
// reason: nil, context.Canceled and context.DeadlineExceeded (how a
// command usually ends on SIGTERM or a shutdown request) are StopShutdown,
// anything else is StopError.
func StopReasonFor(err error) StopReason {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return StopShutdown
	}
	return StopError
}

// Heartbeat interval bounds. The server judges a silent run lost after
// three intervals, so the interval is also how quickly a crash shows.
// Variables so tests can run heartbeats quickly.
var (
	defaultHeartbeatInterval = 15 * time.Minute
	minHeartbeatInterval     = time.Minute
	maxHeartbeatInterval     = time.Hour
)

// ServiceOption configures StartService.
type ServiceOption func(*serviceConfig)

type serviceConfig struct {
	interval   time.Duration
	deployment DeploymentKind
	settings   map[string]string
	gauges     []pendingGauge
}

// WithHeartbeatInterval sets how often the service sends a heartbeat,
// clamped to 1 minute to 1 hour. The default is 15 minutes.
func WithHeartbeatInterval(d time.Duration) ServiceOption {
	return func(c *serviceConfig) { c.interval = d }
}

// WithDeploymentKind reports kind instead of what DetectDeployment finds,
// for a vendor that knows better (an invalid kind is ignored).
func WithDeploymentKind(kind DeploymentKind) ServiceOption {
	return func(c *serviceConfig) {
		if kind.valid() {
			c.deployment = kind
		}
	}
}

// Service is one run of a long-running command, from StartService to Stop.
// While it runs it sends a heartbeat on an interval, so the server can show
// what is running now and tell a crash (heartbeats stop without a stop
// event) from a graceful stop. Its methods are safe for concurrent use and
// on a nil *Service.
type Service struct {
	c        *Client
	command  string
	start    time.Time
	interval time.Duration

	gauges []gauge

	stopOnce sync.Once
	done     chan struct{}
	wg       sync.WaitGroup
}

// StartService begins a service run for a long-running command: the
// counterpart, for a process that runs for hours or days, of the
// RecordCommand a short command gets when it ends. commandPath is the full
// command path, as for RecordCommandInvocation.
//
// It records the session start (if not done yet), sends cli.service.started
// with the heartbeat interval and the deployment kind, and from then on a
// cli.service.heartbeat every interval with the uptime and, at TierBasic+,
// the process's current and peak resident memory and CPU time. Every
// lifecycle event is flushed right away rather than at exit. Call Stop when
// the command ends; a process killed before that simply stops sending
// heartbeats, which the server counts as lost.
//
// Don't call RecordCommand for the same command (cobrasdk doesn't): a
// service run is not a command invocation, and its duration would skew the
// command latency figures.
//
// At each heartbeat the Client re-reads consent from its ConsentProvider
// (see WithConsentProvider). If the user lowered their tier since, the
// lower tier applies from then on, to every record the Client sends; a
// higher one takes a restart. With TierAnonymous the run's events carry no
// session ID, so the server can count them but not tie them into a run.
//
// On a nil or disabled Client it returns a Service that does nothing.
func (c *Client) StartService(ctx context.Context, commandPath string, opts ...ServiceOption) *Service {
	defer recoverGuard(nil)
	if !c.enabled() {
		return &Service{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := serviceConfig{interval: defaultHeartbeatInterval}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	cfg.interval = min(max(cfg.interval, minHeartbeatInterval), maxHeartbeatInterval)

	c.RecordSessionStart(ctx)
	s := &Service{
		c:        c,
		command:  c.commandName(commandPath),
		start:    time.Now(),
		interval: cfg.interval,
		done:     make(chan struct{}),
	}
	sessionID := c.ensureSessionID()
	c.dispatch(func() {
		deployment := cfg.deployment
		if deployment == "" {
			deployment = DetectDeployment()
		}
		attrs := append(s.baseAttrs(),
			attribute.String(AttrDeploymentKind, string(deployment)),
		)
		c.emitEventNow(ctx, EventServiceStarted, otellog.SeverityInfo1, append(attrs, c.identityAttrs(sessionID)...)...)
	})
	for _, g := range cfg.gauges {
		s.gauges = append(s.gauges, gauge{value: c.Value(g.name, g.opts...), read: g.read})
	}
	if cfg.settings != nil {
		s.ReportSettings(ctx, cfg.settings) // flushes the start event too
	} else {
		s.flush(ctx)
	}

	s.wg.Add(1)
	go s.heartbeats(context.WithoutCancel(ctx))
	return s
}

// baseAttrs are the attributes every lifecycle event carries.
func (s *Service) baseAttrs() []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String(AttrCommandName, s.command),
		attribute.Int64(AttrServiceHeartbeatInterval, s.interval.Milliseconds()),
	}
}

func (s *Service) heartbeats(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.heartbeat(ctx)
		case <-s.done:
			return
		case <-s.c.stopCh: // the Client shut down without Stop
			return
		}
	}
}

// heartbeat re-reads consent, sends one heartbeat and flushes.
func (s *Service) heartbeat(ctx context.Context) {
	defer recoverGuard(s.c.counters)
	c := s.c
	if !c.enabled() {
		return
	}
	c.recheckConsent()
	s.sampleGauges(ctx)
	attrs := append(s.baseAttrs(), attribute.Int64(AttrServiceUptimeMs, time.Since(s.start).Milliseconds()))
	if c.currentTier().Allows(TierBasic) {
		attrs = append(attrs, usageAttrs(true)...)
	}
	sessionID := c.ensureSessionID()
	c.dispatch(func() {
		c.emitEventNow(ctx, EventServiceHeartbeat, otellog.SeverityInfo1, append(attrs, c.identityAttrs(sessionID)...)...)
	})
	s.flush(ctx)
}

// usageAttrs reads the process's resource usage: peak RSS and CPU time, and
// the current RSS when withCurrent. A measure the platform can't provide is
// omitted.
func usageAttrs(withCurrent bool) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if withCurrent {
		if rss := currentRSS(); rss > 0 {
			attrs = append(attrs, attribute.Int64(AttrRSSBytes, rss))
		}
	}
	peak, cpu := readProcessUsage()
	if peak > 0 {
		attrs = append(attrs, attribute.Int64(AttrPeakRSSBytes, peak))
	}
	if cpu > 0 {
		attrs = append(attrs, attribute.Int64(AttrCPUTimeMs, cpu))
	}
	return attrs
}

// recheckConsent re-reads the consent provider, if there is one, and lowers
// the tier in force when the user lowered theirs.
func (c *Client) recheckConsent() {
	if c.consent == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	t, err := c.consent.Resolve(ctx)
	if err != nil || !t.valid() {
		t = c.defaultTier
	}
	c.lowerTier(t)
}

// flush hands everything recorded so far to the exporters, bounded by the
// Client's export timeout, so a lifecycle event isn't held until exit.
func (s *Service) flush(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.c.exportTimeout)
	defer cancel()
	_ = s.c.Flush(ctx)
}

// Stop ends the run: it stops the heartbeats and sends cli.service.stopped
// with the uptime, the reason, the exit code and, at TierBasic+, the peak
// resident memory and CPU time, then flushes, bounded by ctx and the
// Client's export timeout. An invalid reason is sent as StopOther. Only the
// first call does anything; safe on a nil Service.
func (s *Service) Stop(ctx context.Context, reason StopReason, exitCode int) {
	if s == nil || s.c == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.stopOnce.Do(func() {
		defer recoverGuard(nil)
		close(s.done)
		s.wg.Wait()
		c := s.c
		if !c.enabled() {
			return
		}
		if !reason.valid() {
			reason = StopOther
		}
		attrs := append(s.baseAttrs(),
			attribute.Int64(AttrServiceUptimeMs, time.Since(s.start).Milliseconds()),
			attribute.String(AttrServiceStopReason, string(reason)),
			attribute.Int(AttrExitCode, exitCode),
		)
		if c.currentTier().Allows(TierBasic) {
			attrs = append(attrs, usageAttrs(false)...)
		}
		sessionID := c.ensureSessionID()
		c.dispatch(func() {
			c.emitEventNow(ctx, EventServiceStopped, otellog.SeverityInfo1, append(attrs, c.identityAttrs(sessionID)...)...)
		})
		s.flush(ctx)
	})
}

// Uptime returns how long the service has been running; 0 on a nil or
// no-op Service.
func (s *Service) Uptime() time.Duration {
	if s == nil || s.c == nil {
		return 0
	}
	return time.Since(s.start)
}

type serviceKey struct{}

// ContextWithService returns a copy of ctx carrying s, so code deeper in a
// long-running command can reach its run (cobrasdk puts it there).
func ContextWithService(ctx context.Context, s *Service) context.Context {
	return context.WithValue(ctx, serviceKey{}, s)
}

// ServiceFromContext returns the Service ContextWithService stored in ctx,
// or nil.
func ServiceFromContext(ctx context.Context) *Service {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(serviceKey{}).(*Service)
	return s
}
