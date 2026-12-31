package cobrasdk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	argvio "github.com/getargvio/argvio-go"
	"github.com/getargvio/argvio-go/internal/fakeotlp"
)

func newTestClient(t *testing.T, tier argvio.Tier) (*argvio.Client, *fakeotlp.Server) {
	t.Helper()
	srv, err := fakeotlp.Start()
	if err != nil {
		t.Fatalf("starting fake OTLP server: %v", err)
	}
	t.Cleanup(srv.Close)

	c, err := argvio.New("test-key", "samplecli", "9.9.9",
		argvio.WithEndpoint(srv.Addr()),
		argvio.WithInsecure(),
		argvio.WithDefaultTier(tier),
		argvio.WithExportTimeout(2*time.Second),
		argvio.WithInstallIDPath(filepath.Join(t.TempDir(), "install-id")),
	)
	if err != nil {
		t.Fatalf("argvio.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = c.Shutdown(ctx)
	})
	return c, srv
}

func flush(t *testing.T, c *argvio.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

func eventAttr(srv *fakeotlp.Server, eventName, key string) (string, bool) {
	for _, rl := range srv.Logs() {
		for _, scope := range rl.GetScopeLogs() {
			for _, rec := range scope.GetLogRecords() {
				if rec.GetEventName() != eventName {
					continue
				}
				for _, kv := range rec.GetAttributes() {
					if kv.GetKey() == key {
						return kv.GetValue().GetStringValue(), true
					}
				}
			}
		}
	}
	return "", false
}

func hasEvent(srv *fakeotlp.Server, eventName string) bool {
	for _, rl := range srv.Logs() {
		for _, scope := range rl.GetScopeLogs() {
			for _, rec := range scope.GetLogRecords() {
				if rec.GetEventName() == eventName {
					return true
				}
			}
		}
	}
	return false
}

func newSampleCLI(run func(*cobra.Command, []string) error) *cobra.Command {
	root := &cobra.Command{Use: "samplecli", Version: "9.9.9"}
	sub := &cobra.Command{
		Use: "sub",
		RunE: func(cmd *cobra.Command, args []string) error {
			if run != nil {
				return run(cmd, args)
			}
			return nil
		},
	}
	sub.Flags().Bool("verbose", false, "verbose output")
	sub.Flags().String("name", "", "a name")
	root.AddCommand(sub)
	return root
}

func TestInstrumentCobraCapturesSuccessfulInvocation(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(nil)
	InstrumentCobra(root, client)

	root.SetArgs([]string{"sub", "--verbose"})
	root.SetOut(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	flush(t, client)

	name, ok := eventAttr(srv, argvio.EventCommandInvoked, argvio.AttrCommandName)
	if !ok || name != "sub" {
		t.Fatalf("expected command name %q, got (%q, %v)", "sub", name, ok)
	}
	if !hasEvent(srv, argvio.EventSessionStarted) {
		t.Fatal("expected a session started event")
	}
	span := srv.Span(argvio.SpanCommandPrefix + "sub")
	if span == nil {
		t.Fatal("expected a cli.command.sub span")
	}
	if code := fakeotlp.Attr(span.GetAttributes(), argvio.AttrExitCode); code.GetIntValue() != 0 || code == nil {
		t.Fatalf("expected exit code 0 on span, got %v", code)
	}
	flags := fakeotlp.Attr(span.GetAttributes(), argvio.AttrFlagNames).GetArrayValue().GetValues()
	if len(flags) != 1 || flags[0].GetStringValue() != "verbose" {
		t.Fatalf("expected flag names [verbose] on span, got %v", flags)
	}
}

func TestInstrumentCobraCapturesFailingCommand(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	wantErr := errors.New("sub failed")
	root := newSampleCLI(func(*cobra.Command, []string) error { return wantErr })
	InstrumentCobra(root, client, WithErrorClassifier(func(err error) argvio.ErrorCategory {
		return argvio.ErrorCategoryValidation
	}))

	root.SetArgs([]string{"sub"})
	root.SetOut(&bytes.Buffer{})
	root.SilenceErrors = true
	root.SilenceUsage = true
	if err := root.Execute(); !errors.Is(err, wantErr) {
		t.Fatalf("Execute() error = %v, want %v", err, wantErr)
	}
	flush(t, client)

	// This is exactly the case a naive PersistentPostRunE-only
	// implementation would miss: Cobra does not run PersistentPostRunE
	// when RunE errors, so exit code / error capture must come from the
	// RunE wrapper, not the persistent hook.
	span := srv.Span(argvio.SpanCommandPrefix + "sub")
	if span == nil {
		t.Fatal("expected a cli.command.sub span even though RunE returned an error")
	}
	if code := fakeotlp.Attr(span.GetAttributes(), argvio.AttrExitCode).GetIntValue(); code != 1 {
		t.Fatalf("expected exit code 1 on span, got %d", code)
	}
	errType, ok := eventAttr(srv, argvio.EventErrorRaised, argvio.AttrErrorType)
	if !ok || errType != string(argvio.ErrorCategoryValidation) {
		t.Fatalf("expected classified error type, got (%q, %v)", errType, ok)
	}
}

func TestInstrumentCobraCapturesHelp(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(nil)
	InstrumentCobra(root, client)

	root.SetArgs([]string{"sub", "--help"})
	root.SetOut(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	flush(t, client)

	if !hasEvent(srv, argvio.EventHelpViewed) {
		t.Fatal("expected cli.help.viewed event for --help invocation")
	}
	if !hasEvent(srv, argvio.EventSessionStarted) {
		t.Fatal("expected a session started event for a --help invocation")
	}
	// --help must not also produce a command span: Cobra returns before
	// running PersistentPreRunE or RunE in this path.
	if srv.Span(argvio.SpanCommandPrefix+"sub") != nil {
		t.Fatal("did not expect a command span for a --help invocation")
	}
}

func TestInstrumentCobraChainsExistingHooks(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(nil)

	var vendorPreRunCalled, vendorHelpCalled bool
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		vendorPreRunCalled = true
		return nil
	}
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		vendorHelpCalled = true
	})

	InstrumentCobra(root, client)

	root.SetArgs([]string{"sub"})
	root.SetOut(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !vendorPreRunCalled {
		t.Fatal("InstrumentCobra must not clobber the vendor's PersistentPreRunE")
	}

	root.SetArgs([]string{"sub", "--help"})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !vendorHelpCalled {
		t.Fatal("InstrumentCobra must not clobber the vendor's HelpFunc")
	}
	flush(t, client)

	if _, ok := eventAttr(srv, argvio.EventCommandInvoked, argvio.AttrCommandName); !ok {
		t.Fatal("expected our own capture to still fire alongside the vendor's chained hook")
	}
}

func TestInstrumentNilSafety(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("InstrumentCobra/Instrument panicked: %v", r)
		}
	}()
	InstrumentCobra(nil, nil)

	root := newSampleCLI(nil)
	InstrumentCobra(root, nil)
	root.SetArgs([]string{"sub"})
	root.SetOut(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute with nil client: %v", err)
	}
}

func TestWithoutRunCaptureDisablesExitCodeCapture(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(nil)
	InstrumentCobra(root, client, WithoutRunCapture())

	root.SetArgs([]string{"sub"})
	root.SetOut(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	flush(t, client)

	if srv.Span(argvio.SpanCommandPrefix+"sub") != nil {
		t.Fatal("WithoutRunCapture should disable automatic exit-code capture")
	}
	if _, ok := eventAttr(srv, argvio.EventCommandInvoked, argvio.AttrCommandName); !ok {
		t.Fatal("command-invocation capture should be unaffected by WithoutRunCapture")
	}
}

func TestRecordExitCapturesCommandsThatExitThemselves(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(nil)
	// Stands in for a command that would call os.Exit(3) after RecordExit.
	root.Commands()[0].RunE = func(cmd *cobra.Command, _ []string) error {
		RecordExit(cmd, client, 3)
		return nil
	}
	InstrumentCobra(root, client, WithoutRunCapture())

	root.SetArgs([]string{"sub", "--verbose"})
	root.SetOut(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	flush(t, client)

	span := srv.Span(argvio.SpanCommandPrefix + "sub")
	if span == nil {
		t.Fatal("expected RecordExit to record a cli.command.sub span")
	}
	if code := fakeotlp.Attr(span.GetAttributes(), argvio.AttrExitCode).GetIntValue(); code != 3 {
		t.Fatalf("expected exit code 3 on span, got %d", code)
	}
	if fakeotlp.Attr(span.GetAttributes(), argvio.AttrDurationMs) == nil {
		t.Fatal("expected a duration measured from the pre-run start time")
	}
}

func TestRecordExitNilSafety(t *testing.T) {
	RecordExit(nil, nil, 1)
	root := newSampleCLI(nil)
	root.SetContext(context.Background())
	RecordExit(root, nil, 1)
}

// exitWith runs "sub" with a RunE that records its own exit through record,
// the way a Fatal(cmd, err) helper would before calling os.Exit.
func exitWith(t *testing.T, client *argvio.Client, instrument []HookOption, record func(*cobra.Command)) {
	t.Helper()
	root := newSampleCLI(nil)
	root.Commands()[0].RunE = func(cmd *cobra.Command, _ []string) error {
		record(cmd)
		return nil
	}
	InstrumentCobra(root, client, append(instrument, WithoutRunCapture())...)
	root.SetArgs([]string{"sub"})
	root.SetOut(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	flush(t, client)
}

func errorType(t *testing.T, srv *fakeotlp.Server) string {
	t.Helper()
	got, ok := eventAttr(srv, argvio.EventErrorRaised, argvio.AttrErrorType)
	if !ok {
		t.Fatal("expected a cli.error.raised event")
	}
	return got
}

func TestRecordExitErrorUsesPerCallClassifier(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	boom := errors.New("boom")
	var classified error
	exitWith(t, client, nil, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, boom, 1, WithErrorClassifier(func(err error) argvio.ErrorCategory {
			classified = err
			return argvio.ErrorCategoryNetwork
		}))
	})

	if classified != boom {
		t.Fatalf("classifier got %v, want %v", classified, boom)
	}
	if got := errorType(t, srv); got != string(argvio.ErrorCategoryNetwork) {
		t.Fatalf("error type = %q, want %q", got, argvio.ErrorCategoryNetwork)
	}
	span := srv.Span(argvio.SpanCommandPrefix + "sub")
	if span == nil {
		t.Fatal("expected a cli.command.sub span")
	}
	if code := fakeotlp.Attr(span.GetAttributes(), argvio.AttrExitCode).GetIntValue(); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
}

func TestRecordExitErrorReusesInstrumentCobraClassifier(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, []HookOption{WithErrorClassifier(func(error) argvio.ErrorCategory {
		return argvio.ErrorCategoryValidation
	})}, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, errors.New("boom"), 1)
	})

	if got := errorType(t, srv); got != string(argvio.ErrorCategoryValidation) {
		t.Fatalf("error type = %q, want %q", got, argvio.ErrorCategoryValidation)
	}
}

func TestRecordExitErrorPerCallClassifierOverridesInstrumentCobra(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, []HookOption{WithErrorClassifier(func(error) argvio.ErrorCategory {
		return argvio.ErrorCategoryValidation
	})}, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, errors.New("boom"), 1, WithErrorClassifier(func(error) argvio.ErrorCategory {
			return argvio.ErrorCategoryNetwork
		}))
	})

	if got := errorType(t, srv); got != string(argvio.ErrorCategoryNetwork) {
		t.Fatalf("error type = %q, want %q", got, argvio.ErrorCategoryNetwork)
	}
}

func TestRecordExitErrorWithoutClassifierIsUnknown(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, nil, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, errors.New("boom"), 1)
	})

	if got := errorType(t, srv); got != string(argvio.ErrorCategoryUnknown) {
		t.Fatalf("error type = %q, want %q", got, argvio.ErrorCategoryUnknown)
	}
}

func TestRecordExitErrorNilErrorWithNonZeroCodeIsRecorded(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, nil, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, nil, 2)
	})

	if got := errorType(t, srv); got != string(argvio.ErrorCategoryUnknown) {
		t.Fatalf("error type = %q, want %q", got, argvio.ErrorCategoryUnknown)
	}
}

func TestRecordExitErrorSuccessRecordsNoError(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, nil, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, nil, 0)
	})

	if hasEvent(srv, argvio.EventErrorRaised) {
		t.Fatal("did not expect a cli.error.raised event for a zero exit")
	}
}

func TestRecordExitStaysUnclassified(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, []HookOption{WithErrorClassifier(func(error) argvio.ErrorCategory {
		return argvio.ErrorCategoryValidation
	})}, func(cmd *cobra.Command) {
		RecordExit(cmd, client, 1)
	})

	if got := errorType(t, srv); got != string(argvio.ErrorCategoryUnknown) {
		t.Fatalf("error type = %q, want %q", got, argvio.ErrorCategoryUnknown)
	}
}

func TestRecordExitErrorNilSafety(t *testing.T) {
	RecordExitError(nil, nil, errors.New("boom"), 1)
	root := newSampleCLI(nil)
	root.SetContext(context.Background())
	RecordExitError(root, nil, errors.New("boom"), 1)
}

func errorReason(srv *fakeotlp.Server) (string, bool) {
	return eventAttr(srv, argvio.EventErrorRaised, argvio.AttrErrorReason)
}

func TestInstrumentCobraRecordsErrorReason(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	root := newSampleCLI(nil)
	root.AddCommand(&cobra.Command{Use: "fail", RunE: func(*cobra.Command, []string) error { return errors.New("boom") }})
	InstrumentCobra(root, client, WithErrorReason(func(error) string { return "no-token" }))
	root.SetArgs([]string{"fail"})
	root.SilenceErrors, root.SilenceUsage = true, true
	_ = root.Execute()
	flush(t, client)

	if got, ok := errorReason(srv); !ok || got != "no-token" {
		t.Fatalf("reason = (%q, %v), want no-token", got, ok)
	}
	if got := errorType(t, srv); got != string(argvio.ErrorCategoryUnknown) {
		t.Fatalf("category = %q, want the default %q", got, argvio.ErrorCategoryUnknown)
	}
}

func TestWithErrorClassificationCallsOnceForBoth(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	calls := 0
	exitWith(t, client, nil, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, errors.New("boom"), 1, WithErrorClassification(func(error) (argvio.ErrorCategory, string) {
			calls++
			return argvio.ErrorCategoryAuth, "no-token"
		}))
	})

	if calls != 1 {
		t.Fatalf("classifier called %d times, want 1", calls)
	}
	if got := errorType(t, srv); got != string(argvio.ErrorCategoryAuth) {
		t.Fatalf("category = %q, want auth", got)
	}
	if got, _ := errorReason(srv); got != "no-token" {
		t.Fatalf("reason = %q, want no-token", got)
	}
}

func TestRecordExitErrorReusesInstrumentCobraReason(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, []HookOption{WithErrorClassification(func(error) (argvio.ErrorCategory, string) {
		return argvio.ErrorCategoryValidation, "invalid-url"
	})}, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, errors.New("boom"), 1)
	})

	if got := errorType(t, srv); got != string(argvio.ErrorCategoryValidation) {
		t.Fatalf("category = %q, want validation", got)
	}
	if got, _ := errorReason(srv); got != "invalid-url" {
		t.Fatalf("reason = %q, want invalid-url", got)
	}
}

func TestRecordExitErrorPerCallOptionsOverrideTreeOneByOne(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, []HookOption{
		WithErrorClassifier(func(error) argvio.ErrorCategory { return argvio.ErrorCategoryValidation }),
		WithErrorReason(func(error) string { return "tree-reason" }),
	}, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, errors.New("boom"), 1,
			WithErrorReason(func(error) string { return "call-reason" }))
	})

	if got := errorType(t, srv); got != string(argvio.ErrorCategoryValidation) {
		t.Fatalf("category = %q, want the tree's validation", got)
	}
	if got, _ := errorReason(srv); got != "call-reason" {
		t.Fatalf("reason = %q, want call-reason", got)
	}
}

func TestLaterClassifierOptionReplacesEarlierOnes(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, nil, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, errors.New("boom"), 1,
			WithErrorClassification(func(error) (argvio.ErrorCategory, string) { return argvio.ErrorCategoryAuth, "first" }),
			WithErrorClassifier(func(error) argvio.ErrorCategory { return argvio.ErrorCategoryNetwork }),
		)
	})

	if got := errorType(t, srv); got != string(argvio.ErrorCategoryNetwork) {
		t.Fatalf("category = %q, want network", got)
	}
	if got, ok := errorReason(srv); ok {
		t.Fatalf("the combined classifier was replaced, reason = %q", got)
	}
}

func TestRecordExitStaysWithoutReason(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, []HookOption{WithErrorReason(func(error) string { return "tree-reason" })}, func(cmd *cobra.Command) {
		RecordExit(cmd, client, 1)
	})

	if got, ok := errorReason(srv); ok {
		t.Fatalf("RecordExit is unclassified, reason = %q", got)
	}
}

func TestNilClassifierOptionsAreIgnored(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierFull)
	exitWith(t, client, nil, func(cmd *cobra.Command) {
		RecordExitError(cmd, client, errors.New("boom"), 1, WithErrorReason(nil), WithErrorClassification(nil), nil)
	})
	if got := errorType(t, srv); got != string(argvio.ErrorCategoryUnknown) {
		t.Fatalf("category = %q, want unknown", got)
	}
}

// runPanicking executes root and returns what its panic value was, or nil if
// it did not panic.
func runPanicking(t *testing.T, root *cobra.Command, args ...string) (recovered any) {
	t.Helper()
	root.SetArgs(args)
	root.SetOut(&bytes.Buffer{})
	root.SilenceErrors = true
	root.SilenceUsage = true
	defer func() { recovered = recover() }()
	_ = root.Execute()
	return nil
}

func exportDump(srv *fakeotlp.Server) string {
	return fmt.Sprintf("%v %v", srv.Logs(), srv.Traces())
}

func TestInstrumentCobraRecordsPanicAndRepanics(t *testing.T) {
	const typed = "user-typed-input-value"
	client, srv := newTestClient(t, argvio.TierBasic)
	boom := errors.New(typed)
	root := newSampleCLI(func(*cobra.Command, []string) error { panic(boom) })
	InstrumentCobra(root, client)

	// The test never calls Flush or Shutdown: the panic path must do it.
	if got := runPanicking(t, root, "sub"); got != boom {
		t.Fatalf("recovered %v, want the original panic value", got)
	}

	span := srv.Span(argvio.SpanCommandPrefix + "sub")
	if span == nil {
		t.Fatal("expected a cli.command.sub span for the panicking command")
	}
	if code := fakeotlp.Attr(span.GetAttributes(), argvio.AttrExitCode).GetIntValue(); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !hasEvent(srv, argvio.EventCommandCompleted) {
		t.Fatal("expected a cli.command.completed event")
	}
	if got, ok := eventAttr(srv, argvio.EventErrorRaised, argvio.AttrErrorType); !ok || got != string(argvio.ErrorCategoryInternal) {
		t.Fatalf("error type = (%q, %v), want %q", got, ok, argvio.ErrorCategoryInternal)
	}
	if got, ok := errorReason(srv); !ok || got != "panic" {
		t.Fatalf("error reason = (%q, %v), want panic", got, ok)
	}
	if strings.Contains(exportDump(srv), typed) {
		t.Fatal("the panic value leaked into the exported telemetry")
	}
}

func TestInstrumentCobraRecordsPanicInRun(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := &cobra.Command{Use: "samplecli", Version: "9.9.9"}
	root.AddCommand(&cobra.Command{Use: "sub", Run: func(*cobra.Command, []string) { panic("boom") }})
	InstrumentCobra(root, client)

	if got := runPanicking(t, root, "sub"); got != "boom" {
		t.Fatalf("recovered %v, want boom", got)
	}
	if got, ok := errorReason(srv); !ok || got != "panic" {
		t.Fatalf("error reason = (%q, %v), want panic", got, ok)
	}
}

func TestInstrumentCobraPanicIgnoresClassifier(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(func(*cobra.Command, []string) error { panic("boom") })
	InstrumentCobra(root, client, WithErrorClassification(func(error) (argvio.ErrorCategory, string) {
		return argvio.ErrorCategoryNetwork, "vendor-reason"
	}))

	runPanicking(t, root, "sub")
	if got, _ := eventAttr(srv, argvio.EventErrorRaised, argvio.AttrErrorType); got != string(argvio.ErrorCategoryInternal) {
		t.Fatalf("error type = %q, want internal", got)
	}
	if got, _ := errorReason(srv); got != "panic" {
		t.Fatalf("error reason = %q, want panic", got)
	}
}

func TestWithoutPanicCaptureRecordsNothingAndStillPanics(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(func(*cobra.Command, []string) error { panic("boom") })
	InstrumentCobra(root, client, WithoutPanicCapture())

	if got := runPanicking(t, root, "sub"); got != "boom" {
		t.Fatalf("recovered %v, want boom", got)
	}
	flush(t, client)
	if hasEvent(srv, argvio.EventCommandCompleted) || hasEvent(srv, argvio.EventErrorRaised) {
		t.Fatal("expected nothing recorded for the command with WithoutPanicCapture")
	}
}

func TestPanicCaptureWithNilClient(t *testing.T) {
	root := newSampleCLI(func(*cobra.Command, []string) error { panic("boom") })
	InstrumentCobra(root, nil)
	if got := runPanicking(t, root, "sub"); got != "boom" {
		t.Fatalf("recovered %v, want boom", got)
	}
}

func TestCommandSpanListsSetAndDefaultFlags(t *testing.T) {
	client, srv := newTestClient(t, argvio.TierBasic)
	root := newSampleCLI(nil)
	root.PersistentFlags().String("config", "/home/someone/.samplecli", "")
	sub, _, _ := root.Find([]string{"sub"})
	sub.Flags().Bool("secret-toggle", false, "")
	_ = sub.Flags().MarkHidden("secret-toggle")
	sub.Flags().Bool("old", false, "")
	_ = sub.Flags().MarkDeprecated("old", "gone")
	InstrumentCobra(root, client)

	root.SetArgs([]string{"sub", "--verbose"})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	flush(t, client)

	attrs := srv.Span("cli.command.sub").GetAttributes()
	names := func(key string) string {
		var out []string
		for _, v := range fakeotlp.Attr(attrs, key).GetArrayValue().GetValues() {
			out = append(out, v.GetStringValue())
		}
		return strings.Join(out, ",")
	}
	if got := names(argvio.AttrFlagNames); got != "verbose" {
		t.Errorf("set flags = %q, want verbose", got)
	}
	if got := names(argvio.AttrFlagDefaults); got != "config,name" {
		t.Errorf("default flags = %q, want config,name", got)
	}
}
