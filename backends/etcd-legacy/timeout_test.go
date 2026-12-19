package etcdlegacy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/fayrus/registrator/internal/bridge"
)

// newHungAdapter builds the adapter through the factory against an etcd that
// answers the version check and then never answers again, as when packets are
// dropped, or (stallBody) stops in the middle of the response body.
func newHungAdapter(t *testing.T, stallBody bool, version string) *EtcdAdapter {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			_, _ = w.Write([]byte(version))
			return
		}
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

	u, err := url.Parse("etcd-legacy://" + srv.Listener.Addr().String() + "/services")
	if err != nil {
		t.Fatal(err)
	}
	a, err := new(Factory).New(u)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a.(*EtcdAdapter)
}

func TestCallsTimeOutWhenEtcdDoesNotAnswer(t *testing.T) {
	svc := &bridge.Service{Name: "web", ID: "web-1", IP: "10.0.0.1", Port: 8080}
	calls := map[string]func(*EtcdAdapter) error{
		"Ping":       func(a *EtcdAdapter) error { return a.Ping() },
		"Register":   func(a *EtcdAdapter) error { return a.Register(svc) },
		"Deregister": func(a *EtcdAdapter) error { return a.Deregister(svc) },
		"Services":   func(a *EtcdAdapter) error { _, err := a.Services(); return err },
	}
	versions := map[string]string{
		"v0": "etcd 0.4.6",
		"v2": `{"etcdserver":"2.3.8","etcdcluster":"2.3.0"}`,
	}
	modes := map[string]bool{"no response": false, "stalled body": true}
	for mode, stallBody := range modes {
		for client, version := range versions {
			for name, call := range calls {
				t.Run(mode+"/"+client+"/"+name, func(t *testing.T) {
					a := newHungAdapter(t, stallBody, version)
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
}
