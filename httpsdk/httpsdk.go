// Package httpsdk records the requests a long-running process serves over
// net/http as operations (argvio.Client.RecordOperation): one histogram
// per route template, method and outcome, never one record per request.
//
//	mux := http.NewServeMux()
//	mux.HandleFunc("GET /users/{id}", getUser)
//	http.ListenAndServe(addr, httpsdk.Middleware(client, mux))
//
// The operation name is the route the request matched, never its path:
// "GET /users/{id}", not "GET /users/42". With http.ServeMux (Go 1.22
// patterns) it comes from http.Request.Pattern, which the mux sets on the
// request it routes; any other router needs WithRoute.
package httpsdk

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	argvio "github.com/getargvio/argvio-go"
)

// Option configures Middleware.
type Option func(*config)

type config struct {
	route func(*http.Request) string
}

// WithRoute sets how the route template of a served request is found, for
// routers other than http.ServeMux. It is called after the handler
// returned, with the request the middleware received, and must return the
// matched template ("/users/{id}"), or "" when no route matched. A route
// without a method is prefixed with the request's method. For chi:
//
//	httpsdk.WithRoute(func(r *http.Request) string {
//	    return chi.RouteContext(r.Context()).RoutePattern()
//	})
func WithRoute(f func(*http.Request) string) Option {
	return func(c *config) { c.route = f }
}

// Middleware wraps next so every request it serves is recorded on client
// as an OperationHTTP: the route's template as the name, the status as the
// outcome (5xx server error, 4xx client error), and the time until the
// handler returned. A request that matched no route is recorded as
// "unmatched", a request whose client went away first as canceled, and a
// handler that panics as a server error before the panic goes on. Safe
// with a nil or disabled client.
func Middleware(client *argvio.Client, next http.Handler, opts ...Option) http.Handler {
	cfg := config{route: servemuxRoute}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if client.Disabled() {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		panicked := true
		defer func() {
			outcome := argvio.OutcomeForHTTPStatus(rec.status())
			switch {
			case panicked:
				outcome = argvio.OutcomeServerError
			case errors.Is(r.Context().Err(), context.Canceled):
				outcome = argvio.OutcomeCanceled
			}
			client.RecordOperation(r.Context(), operationName(r, cfg.route(r)), argvio.OperationHTTP, outcome, time.Since(start))
		}()
		next.ServeHTTP(rec, r)
		panicked = false
	})
}

// servemuxRoute reads the pattern http.ServeMux matched, which it stores on
// the request it routes (the same *http.Request the middleware holds).
func servemuxRoute(r *http.Request) string {
	return r.Pattern
}

// operationName builds "METHOD /path/{template}" from a matched route:
// the host part of a ServeMux pattern ("example.com/x") is dropped, and the
// request's method is added when the pattern has none.
func operationName(r *http.Request, route string) string {
	route = strings.TrimSpace(route)
	if route == "" {
		return argvio.OperationUnmatched
	}
	method, path, hasMethod := strings.Cut(route, " ")
	if !hasMethod {
		method, path = r.Method, route
	}
	path = strings.TrimSpace(path)
	if i := strings.IndexByte(path, '/'); i > 0 {
		path = path[i:] // drop a host
	}
	return method + " " + path
}

// statusRecorder remembers the status a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.code == 0 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer
// (flushing, hijacking, deadlines).
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// Flush keeps streaming handlers that assert http.Flusher working.
func (s *statusRecorder) Flush() {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	_ = http.NewResponseController(s.ResponseWriter).Flush()
}

func (s *statusRecorder) status() int {
	if s.code == 0 {
		return http.StatusOK
	}
	return s.code
}
