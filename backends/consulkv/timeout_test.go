package consul

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// newHungAdapter builds the adapter through the factory against a Consul API
// that accepts requests and never answers, as when packets are dropped, or
// (stallBody) that stops in the middle of the response body.
func newHungAdapter(t *testing.T, stallBody bool) *ConsulKVAdapter {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stallBody {
			// Send the headers and part of the body, then stop.
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{"))
			w.(http.Flusher).Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	saved := requestTimeout
	requestTimeout = 50 * time.Millisecond
	t.Cleanup(func() { requestTimeout = saved })

	u, err := url.Parse("consulkv://" + srv.Listener.Addr().String() + "/services")
	if err != nil {
		t.Fatal(err)
	}
	a, err := new(Factory).New(u)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a.(*ConsulKVAdapter)
}

func TestCallsTimeOutWhenConsulDoesNotAnswer(t *testing.T) {
	calls := map[string]func(*ConsulKVAdapter) error{
		"Ping":       func(a *ConsulKVAdapter) error { return a.Ping() },
		"Register":   func(a *ConsulKVAdapter) error { return a.Register(testSvc()) },
		"Deregister": func(a *ConsulKVAdapter) error { return a.Deregister(testSvc()) },
		"Services":   func(a *ConsulKVAdapter) error { _, err := a.Services(); return err },
	}
	modes := map[string]bool{"no response": false, "stalled body": true}
	for mode, stallBody := range modes {
		for name, call := range calls {
			t.Run(mode+"/"+name, func(t *testing.T) {
				a := newHungAdapter(t, stallBody)
				done := make(chan error, 1)
				go func() { done <- call(a) }()
				select {
				case err := <-done:
					// A call that ignores the body may succeed; it only must not block.
					if err == nil && !stallBody {
						t.Fatal("expected a timeout error, got nil")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("call still blocked after 5s; no request timeout")
				}
			})
		}
	}
}
