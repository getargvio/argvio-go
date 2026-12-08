package grpcsdk

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	argvio "github.com/getargvio/argvio-go"
	"github.com/getargvio/argvio-go/internal/fakeotlp"
)

type fakeStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s fakeStream) Context() context.Context { return s.ctx }

func TestInterceptors(t *testing.T) {
	srv, err := fakeotlp.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c, err := argvio.New("k", "srv", "1.0.0", argvio.WithEndpoint(srv.Addr()), argvio.WithInsecure(),
		argvio.WithExportTimeout(2*time.Second), argvio.WithoutDefault(),
		argvio.WithInstallIDPath(filepath.Join(t.TempDir(), "id")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Shutdown(context.Background()) }()
	ctx := context.Background()

	unary := UnaryServerInterceptor(c)
	info := &grpc.UnaryServerInfo{FullMethod: "/pkg.Users/Get"}
	for _, e := range []error{nil, nil, status.Error(codes.NotFound, "x"), errors.New("plain")} {
		_, _ = unary(ctx, nil, info, func(context.Context, any) (any, error) { return nil, e })
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = unary(ctx, nil, info, func(context.Context, any) (any, error) { panic("boom") })
	}()
	stream := StreamServerInterceptor(c)
	_ = stream(nil, fakeStream{ctx: ctx}, &grpc.StreamServerInfo{FullMethod: "/pkg.Users/Watch"},
		func(any, grpc.ServerStream) error { return status.Error(codes.Canceled, "") })

	fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.Flush(fctx); err != nil {
		t.Fatal(err)
	}
	got := map[string]uint64{}
	for _, rm := range srv.Metrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				if m.GetName() != argvio.MetricOperationDuration {
					continue
				}
				for _, dp := range m.GetHistogram().GetDataPoints() {
					a := dp.GetAttributes()
					got[fakeotlp.Attr(a, argvio.AttrOperationName).GetStringValue()+"|"+
						fakeotlp.Attr(a, argvio.AttrOperationKind).GetStringValue()+"|"+
						fakeotlp.Attr(a, argvio.AttrOperationOutcome).GetStringValue()] += dp.GetCount()
				}
			}
		}
	}
	want := map[string]uint64{
		"/pkg.Users/Get|grpc|ok":           2,
		"/pkg.Users/Get|grpc|client_error": 1,
		"/pkg.Users/Get|grpc|server_error": 2, // a plain error and the panic
		"/pkg.Users/Watch|grpc|canceled":   1,
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("%s = %d, want %d (all: %v)", k, got[k], n, got)
		}
	}
}

func TestOutcomeForError(t *testing.T) {
	for code, want := range map[codes.Code]argvio.Outcome{
		codes.OK: argvio.OutcomeOK, codes.Canceled: argvio.OutcomeCanceled,
		codes.PermissionDenied: argvio.OutcomeClientError, codes.Unavailable: argvio.OutcomeServerError,
	} {
		var err error
		if code != codes.OK {
			err = status.Error(code, "")
		}
		if got := OutcomeForError(err); got != want {
			t.Errorf("%v: %s, want %s", code, got, want)
		}
	}
}
