package httpsdk

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	argvio "github.com/getargvio/argvio-go"
	"github.com/getargvio/argvio-go/internal/fakeotlp"
)

func newClient(t *testing.T) (*argvio.Client, *fakeotlp.Server) {
	t.Helper()
	srv, err := fakeotlp.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	c, err := argvio.New("k", "srv", "1.0.0", argvio.WithEndpoint(srv.Addr()), argvio.WithInsecure(),
		argvio.WithExportTimeout(2*time.Second), argvio.WithoutDefault(),
		argvio.WithInstallIDPath(filepath.Join(t.TempDir(), "id")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return c, srv
}

// calls counts exported calls per "name|outcome".
func calls(t *testing.T, c *argvio.Client, srv *fakeotlp.Server) map[string]uint64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	out := map[string]uint64{}
	for _, rm := range srv.Metrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				if m.GetName() != argvio.MetricOperationDuration {
					continue
				}
				for _, dp := range m.GetHistogram().GetDataPoints() {
					a := dp.GetAttributes()
					if k := fakeotlp.Attr(a, argvio.AttrOperationKind).GetStringValue(); k != "http" {
						t.Errorf("kind = %q", k)
					}
					out[fakeotlp.Attr(a, argvio.AttrOperationName).GetStringValue()+"|"+
						fakeotlp.Attr(a, argvio.AttrOperationOutcome).GetStringValue()] += dp.GetCount()
				}
			}
		}
	}
	return out
}

func TestMiddlewareWithServeMux(t *testing.T) {
	c, srv := newClient(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "0" {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/boom", func(http.ResponseWriter, *http.Request) { panic("boom") })
	mux.HandleFunc("example.com/hosted", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	h := Middleware(c, mux)

	serve := func(method, target string) {
		defer func() { _ = recover() }()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, target, nil))
	}
	serve("GET", "/users/42")
	serve("GET", "/users/7")
	serve("GET", "/users/0")
	serve("GET", "/nope/123")
	serve("POST", "/boom")
	serve("GET", "http://example.com/hosted")

	got := calls(t, c, srv)
	want := map[string]uint64{
		"GET /users/{id}|ok":           2,
		"GET /users/{id}|client_error": 1,
		"unmatched|client_error":       1,
		"POST /boom|server_error":      1,
		"GET /hosted|server_error":     1,
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("%s = %d, want %d (all: %v)", k, got[k], n, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestMiddlewareCustomRouteAndCancel(t *testing.T) {
	c, srv := newClient(t)
	h := Middleware(c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}), WithRoute(func(*http.Request) string { return "/items/{id}" }))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("PUT", "/items/9", nil).WithContext(ctx))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("PUT", "/items/9", nil))
	got := calls(t, c, srv)
	if got["PUT /items/{id}|canceled"] != 1 || got["PUT /items/{id}|ok"] != 1 {
		t.Errorf("got %v", got)
	}
}

func TestMiddlewareKeepsFlusher(t *testing.T) {
	var flushed bool
	h := Middleware(nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, flushed = w.(http.Flusher)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	c, _ := newClient(t)
	h = Middleware(c, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f, ok := w.(http.Flusher)
		flushed = ok
		if ok {
			f.Flush()
		}
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if !flushed || !rec.Flushed {
		t.Error("the wrapped writer must still flush")
	}
}
