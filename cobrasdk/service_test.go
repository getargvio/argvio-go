package cobrasdk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/spf13/cobra"

	argvio "github.com/getargvio/argvio-go"
)

func runCLI(root *cobra.Command, args ...string) error {
	root.SetArgs(args)
	root.SetOut(&bytes.Buffer{})
	root.SilenceErrors = true
	root.SilenceUsage = true
	return root.Execute()
}

func TestServiceCommandIsReportedAsARun(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		wantReason string
		wantError  bool
	}{
		"graceful":        {nil, "shutdown", false},
		"canceled":        {fmt.Errorf("serve: %w", context.Canceled), "shutdown", false},
		"failed to start": {errors.New("listen: address in use"), "error", true},
	} {
		t.Run(name, func(t *testing.T) {
			client, srv := newTestClient(t, argvio.TierBasic)
			var inside *argvio.Service
			root := newSampleCLI(func(cmd *cobra.Command, _ []string) error {
				inside = argvio.ServiceFromContext(cmd.Context())
				return tc.err
			})
			sub, _, _ := root.Find([]string{"sub"})
			MarkService(sub)
			InstrumentCobra(root, client)

			_ = runCLI(root, "sub")
			// No flush: Stop flushes the stop event itself.
			if inside == nil {
				t.Fatal("the command's context should carry its service run")
			}
			if !hasEvent(srv, argvio.EventServiceStarted) {
				t.Error("no cli.service.started")
			}
			if got, ok := eventAttr(srv, argvio.EventServiceStopped, argvio.AttrServiceStopReason); !ok || got != tc.wantReason {
				t.Errorf("stop reason = (%q, %v), want %q", got, ok, tc.wantReason)
			}
			flush(t, client)
			if srv.Span(argvio.SpanCommandPrefix+"sub") != nil || hasEvent(srv, argvio.EventCommandCompleted) {
				t.Error("a service command must not be recorded as a completed command")
			}
			if hasEvent(srv, argvio.EventErrorRaised) != tc.wantError {
				t.Errorf("error recorded = %v, want %v", !tc.wantError, tc.wantError)
			}
		})
	}
}

func TestServiceCommandPanic(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(func(*cobra.Command, []string) error { panic("boom") })
	sub, _, _ := root.Find([]string{"sub"})
	InstrumentCobra(root, client)
	MarkService(sub) // after InstrumentCobra works too

	if got := runPanicking(t, root, "sub"); got != "boom" {
		t.Fatalf("recovered %v, want boom", got)
	}
	if got, ok := eventAttr(srv, argvio.EventServiceStopped, argvio.AttrServiceStopReason); !ok || got != "panic" {
		t.Errorf("stop reason = (%q, %v), want panic", got, ok)
	}
	if got, ok := errorReason(srv); !ok || got != "panic" {
		t.Errorf("error reason = (%q, %v), want panic", got, ok)
	}
}

func TestUnmarkedCommandIsUnchanged(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(nil)
	InstrumentCobra(root, client)
	_ = runCLI(root, "sub")
	flush(t, client)
	if hasEvent(srv, argvio.EventServiceStarted) || srv.Span(argvio.SpanCommandPrefix+"sub") == nil {
		t.Error("an unmarked command must be recorded as a command, not a service")
	}
	if IsService(nil) {
		t.Error("IsService(nil)")
	}
}
