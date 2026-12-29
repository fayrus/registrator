package etcdlegacy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	etcd2 "github.com/coreos/go-etcd/etcd"
	"github.com/stretchr/testify/assert"
	etcd "gopkg.in/coreos/go-etcd.v0/etcd"
)

type fakeV0Client struct {
	getErr  error
	node    *etcd.Node
	lastGet string
}

func (f *fakeV0Client) Set(_, _ string, _ uint64) (*etcd.Response, error) {
	return nil, nil
}

func (f *fakeV0Client) Delete(_ string, _ bool) (*etcd.Response, error) {
	return nil, nil
}

func (f *fakeV0Client) Get(key string, _, _ bool) (*etcd.Response, error) {
	f.lastGet = key
	return &etcd.Response{Node: f.node}, f.getErr
}

func (f *fakeV0Client) SendRequest(_ *etcd.RawRequest) (*etcd.RawResponse, error) {
	return nil, nil
}

func (f *fakeV0Client) SyncCluster() bool {
	return true
}

type fakeV2Client struct {
	getErr  error
	setErr  error
	delErr  error
	sendErr error
	node    *etcd2.Node
	lastGet string
}

func (f *fakeV2Client) Set(_, _ string, _ uint64) (*etcd2.Response, error) {
	return nil, f.setErr
}

func (f *fakeV2Client) Delete(_ string, _ bool) (*etcd2.Response, error) {
	return nil, f.delErr
}

func (f *fakeV2Client) Get(key string, _, _ bool) (*etcd2.Response, error) {
	f.lastGet = key
	return &etcd2.Response{Node: f.node}, f.getErr
}

func (f *fakeV2Client) SendRequest(_ *etcd2.RawRequest) (*etcd2.RawResponse, error) {
	return nil, f.sendErr
}

func (f *fakeV2Client) SyncCluster() bool {
	return true
}

func TestServices_ListsRegisteredServicesFromV2Client(t *testing.T) {
	c := &fakeV2Client{node: &etcd2.Node{
		Key: "/services",
		Dir: true,
		Nodes: etcd2.Nodes{
			{
				Key: "/services/web",
				Dir: true,
				Nodes: etcd2.Nodes{
					{Key: "/services/web/host:web:80", Value: "10.0.0.1:8080"},
				},
			},
			{
				Key: "/services/api",
				Dir: true,
				Nodes: etcd2.Nodes{
					{Key: "/services/api/host:api:9000", Value: "[2001:db8::1]:9000"},
				},
			},
		},
	}}

	svcs, err := (&EtcdAdapter{client2: c, path: "/services"}).Services()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.lastGet != "/services" {
		t.Errorf("unexpected get path: %s", c.lastGet)
	}
	if len(svcs) != 2 {
		t.Fatalf("expected 2 services, got %d", len(svcs))
	}
	if svcs[0].Name != "web" || svcs[0].ID != "host:web:80" || svcs[0].IP != "10.0.0.1" || svcs[0].Port != 8080 {
		t.Errorf("unexpected first service: %+v", svcs[0])
	}
	if svcs[1].Name != "api" || svcs[1].ID != "host:api:9000" || svcs[1].IP != "2001:db8::1" || svcs[1].Port != 9000 {
		t.Errorf("unexpected second service: %+v", svcs[1])
	}
}

func TestServices_ListsRegisteredServicesFromV0Client(t *testing.T) {
	c := &fakeV0Client{node: &etcd.Node{
		Key: "/services",
		Dir: true,
		Nodes: etcd.Nodes{
			{
				Key: "/services/web",
				Dir: true,
				Nodes: etcd.Nodes{
					{Key: "/services/web/host:web:80", Value: "10.0.0.1:8080"},
				},
			},
		},
	}}

	svcs, err := (&EtcdAdapter{client: c, path: "/services"}).Services()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.lastGet != "/services" {
		t.Errorf("unexpected get path: %s", c.lastGet)
	}
	if len(svcs) != 1 {
		t.Fatalf("expected 1 service, got %d", len(svcs))
	}
	if svcs[0].Name != "web" || svcs[0].ID != "host:web:80" || svcs[0].IP != "10.0.0.1" || svcs[0].Port != 8080 {
		t.Errorf("unexpected service: %+v", svcs[0])
	}
}

func TestServices_SkipsMalformedEntries(t *testing.T) {
	c := &fakeV2Client{node: &etcd2.Node{
		Key: "/services",
		Dir: true,
		Nodes: etcd2.Nodes{
			{Key: "/services/web/host:web:80", Value: "10.0.0.1:8080"},
			{Key: "/services/missing-id", Value: "10.0.0.2:8080"},
			{Key: "/services/api/host:api:9000", Value: "not-an-address"},
			{Key: "/services/db/host:db:5432", Value: "10.0.0.3:not-a-port"},
		},
	}}

	svcs, err := (&EtcdAdapter{client2: c, path: "/services"}).Services()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(svcs) != 1 {
		t.Fatalf("expected 1 service, got %d", len(svcs))
	}
	if svcs[0].Name != "web" {
		t.Errorf("unexpected service: %+v", svcs[0])
	}
}

func TestFetchVersion_TimesOutOnSlowEndpoint(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := fetchVersion(ctx, srv.URL)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
}

func TestNew_SelectsClientFromVersion(t *testing.T) {
	cases := []struct {
		name    string
		version string
		wantV0  bool
	}{
		{name: "v0.4", version: "etcd 0.4.6", wantV0: true},
		{name: "v0.4 with v prefix", version: "etcd v0.4.6", wantV0: true},
		{name: "v2", version: `{"etcdserver":"3.5.17","etcdcluster":"3.5.0"}`, wantV0: false},
		{name: "v2 with 0.4", version: `{"etcdserver":"2.0.4","etcdcluster":"2.0.0"}`, wantV0: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.version))
			}))
			defer srv.Close()

			uri, err := url.Parse("etcd-legacy://" + srv.Listener.Addr().String() + "/services")
			if err != nil {
				t.Fatal(err)
			}
			adapter, err := new(Factory).New(uri)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			a := adapter.(*EtcdAdapter)
			if gotV0 := a.client != nil; gotV0 != tc.wantV0 {
				t.Errorf("v0 client selected = %v, want %v", gotV0, tc.wantV0)
			}
		})
	}
}

func TestNew_ReturnsErrorWhenVersionUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.Listener.Addr().String()
	srv.Close()

	uri, err := url.Parse("etcd-legacy://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := new(Factory).New(uri); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestServices_ReturnsErrorOnGetFail(t *testing.T) {
	_, err := (&EtcdAdapter{
		client2: &fakeV2Client{getErr: errors.New("etcd: unavailable")},
		path:    "/services",
	}).Services()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestNew_ReturnsErrorOnBadVersionReply(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "status 500", status: http.StatusInternalServerError, body: "etcd 0.4.6"},
		{name: "reply too big", status: http.StatusOK, body: strings.Repeat("a", maxVersionSize+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			uri, err := url.Parse("etcd-legacy://" + srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := new(Factory).New(uri); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

func TestTTLSeconds(t *testing.T) {
	tests := []struct {
		name string
		ttl  int
		want uint64
	}{
		{"zero means no expiry", 0, 0},
		{"positive passes through", 30, 30},
		{"negative means no expiry", -1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ttlSeconds(tt.ttl))
		})
	}
}
