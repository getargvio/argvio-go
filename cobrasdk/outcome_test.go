package cobrasdk

import (
	"context"
	"errors"
	"testing"

	"github.com/spf13/cobra"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/getargvio/argvio-go"
	"github.com/getargvio/argvio-go/internal/fakeotlp"
)

// A scanner exits 1 both when it found something and when it broke: the
// integration tells the two apart, and the exit code is reported either way.
func TestWithOutcome(t *testing.T) {
	scanner := WithOutcome(func(e Exit) argvio.CommandOutcome {
		if e.Command.Name() == "sub" && e.Code == 1 && e.Err == nil {
			return argvio.CommandSuccess
		}
		return argvio.CommandOutcomeByExitCode
	})
	found := func(cmd *cobra.Command, c *argvio.Client) { RecordExit(cmd, c, 1) }
	broke := func(cmd *cobra.Command, c *argvio.Client) { RecordExitError(cmd, c, errors.New("boom"), 1) }

	for _, tt := range []struct {
		name    string
		opts    []HookOption
		end     func(*cobra.Command, *argvio.Client)
		outcome string
		failed  bool
	}{
		{"default: any non-zero code fails", nil, found, "", true},
		{"found something", []HookOption{scanner}, found, "success", false},
		{"broke with the same code", []HookOption{scanner}, broke, "", true},
		{"a panicking function decides nothing", []HookOption{WithOutcome(func(Exit) argvio.CommandOutcome { panic("bug") })}, found, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, srv := newTestClient(t, argvio.TierBasic)
			root := newSampleCLI(nil)
			InstrumentCobra(root, client, tt.opts...)
			sub, _, _ := root.Find([]string{"sub"})
			sub.SetContext(context.Background())
			tt.end(sub, client)
			flush(t, client)

			span := srv.Span("cli.command.sub")
			if got := fakeotlp.Attr(span.GetAttributes(), argvio.AttrOutcome).GetStringValue(); got != tt.outcome {
				t.Errorf("outcome = %q, want %q", got, tt.outcome)
			}
			if got, _ := eventAttr(srv, argvio.EventCommandCompleted, argvio.AttrOutcome); got != tt.outcome {
				t.Errorf("completed event outcome = %q, want %q", got, tt.outcome)
			}
			if got := fakeotlp.Attr(span.GetAttributes(), argvio.AttrExitCode).GetIntValue(); got != 1 {
				t.Errorf("exit code = %d, want 1", got)
			}
			if got := span.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR; got != tt.failed {
				t.Errorf("span error = %v, want %v", got, tt.failed)
			}
			if got := hasEvent(srv, argvio.EventErrorRaised); got != tt.failed {
				t.Errorf("error recorded = %v, want %v", got, tt.failed)
			}
		})
	}
}

// An error returned from RunE can be a success too, and a zero exit a failure.
func TestWithOutcomeOfReturnedError(t *testing.T) {
	errFindings := errors.New("findings")
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(func(*cobra.Command, []string) error { return errFindings })
	InstrumentCobra(root, client, WithOutcome(func(e Exit) argvio.CommandOutcome {
		if errors.Is(e.Err, errFindings) {
			return argvio.CommandSuccess
		}
		return argvio.CommandOutcomeByExitCode
	}))
	root.SetArgs([]string{"sub"})
	root.SilenceErrors, root.SilenceUsage = true, true
	if err := root.Execute(); !errors.Is(err, errFindings) {
		t.Fatalf("Execute = %v, want the command's own error", err)
	}
	flush(t, client)
	if hasEvent(srv, argvio.EventErrorRaised) {
		t.Error("a success should record no error")
	}

	client.RecordCommand(context.Background(), argvio.CommandResult{Path: "samplecli quiet", Outcome: argvio.CommandFailure})
	client.RecordCommand(context.Background(), argvio.CommandResult{Path: "samplecli odd", Outcome: "whatever"})
	flush(t, client)
	if srv.Span("cli.command.quiet").GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR {
		t.Error("a declared failure should be an error even with exit code 0")
	}
	if fakeotlp.Attr(srv.Span("cli.command.odd").GetAttributes(), argvio.AttrOutcome) != nil {
		t.Error("an unknown outcome should not be sent")
	}
}
