// Package grpcsdk records the RPCs a long-running gRPC server handles as
// operations (argvio.Client.RecordOperation): one histogram per method and
// outcome, never one record per call.
//
//	srv := grpc.NewServer(
//	    grpc.ChainUnaryInterceptor(grpcsdk.UnaryServerInterceptor(client)),
//	    grpc.ChainStreamInterceptor(grpcsdk.StreamServerInterceptor(client)),
//	)
//
// The operation name is the full method ("/pkg.Service/Method"), a fixed
// identifier from the service definition.
package grpcsdk

import (
	"context"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	argvio "github.com/getargvio/argvio-go"
)

// UnaryServerInterceptor records every unary call as an OperationGRPC.
// Safe with a nil or disabled client.
func UnaryServerInterceptor(client *argvio.Client) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		if client.Disabled() {
			return handler(ctx, req)
		}
		start := time.Now()
		panicked := true
		defer func() {
			outcome := OutcomeForError(err)
			if panicked {
				outcome = argvio.OutcomeServerError
			}
			client.RecordOperation(ctx, info.FullMethod, argvio.OperationGRPC, outcome, time.Since(start))
		}()
		resp, err = handler(ctx, req)
		panicked = false
		return resp, err
	}
}

// StreamServerInterceptor records every streaming call as an
// OperationGRPC, timed until the handler returns. Safe with a nil or
// disabled client.
func StreamServerInterceptor(client *argvio.Client) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		if client.Disabled() {
			return handler(srv, ss)
		}
		start := time.Now()
		panicked := true
		defer func() {
			outcome := OutcomeForError(err)
			if panicked {
				outcome = argvio.OutcomeServerError
			}
			client.RecordOperation(ss.Context(), info.FullMethod, argvio.OperationGRPC, outcome, time.Since(start))
		}()
		err = handler(srv, ss)
		panicked = false
		return err
	}
}

// OutcomeForError maps a handler's error to an Outcome by its gRPC status
// code: OK is a success, Canceled a canceled call, the codes that describe a
// bad request (InvalidArgument, NotFound, AlreadyExists, PermissionDenied,
// Unauthenticated, FailedPrecondition, OutOfRange) a client error, and
// every other code a server error.
func OutcomeForError(err error) argvio.Outcome {
	switch status.Code(err) {
	case codes.OK:
		return argvio.OutcomeOK
	case codes.Canceled:
		return argvio.OutcomeCanceled
	case codes.InvalidArgument, codes.NotFound, codes.AlreadyExists, codes.PermissionDenied,
		codes.Unauthenticated, codes.FailedPrecondition, codes.OutOfRange:
		return argvio.OutcomeClientError
	default:
		return argvio.OutcomeServerError
	}
}
