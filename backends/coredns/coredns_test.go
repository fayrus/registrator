package coredns

import (
	"context"
	"errors"
	"net/url"
	"testing"

	"github.com/fayrus/registrator/internal/bridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestClose_ClosesClient(t *testing.T) {
	// clientv3.New does not dial until the first request.
	client, err := clientv3.New(clientv3.Config{Endpoints: []string{"127.0.0.1:1"}})
	require.NoError(t, err)

	a := &CoreDNSAdapter{client: client, prefix: "/skydns", zone: "local"}
	require.NoError(t, a.Close())
	assert.Error(t, client.Ctx().Err(), "client context is still active after Close")
}

func newTestAdapter(zone string) *CoreDNSAdapter {
	return &CoreDNSAdapter{prefix: "/skydns", zone: zone}
}

func newTestService(id, name, ip string, port int) *bridge.Service {
	return &bridge.Service{ID: id, Name: name, IP: ip, Port: port}
}

func TestReverseDomain(t *testing.T) {
	assert.Equal(t, "local/service", reverseDomain("service.local"))
	assert.Equal(t, "com/example/api", reverseDomain("api.example.com"))
	assert.Equal(t, "local", reverseDomain("local"))
}

func TestServiceKey(t *testing.T) {
	a := newTestAdapter("service.local")
	svc := newTestService("host1:whoami:8080", "whoami", "1.2.3.4", 8080)
	key := a.serviceKey(svc)
	assert.Equal(t, "/skydns/local/service/whoami/host1-whoami-8080", key)
}

func TestServiceKey_CustomPrefix(t *testing.T) {
	a := &CoreDNSAdapter{prefix: "/dns", zone: "service.local"}
	svc := newTestService("host:svc:80", "api", "10.0.0.1", 80)
	key := a.serviceKey(svc)
	assert.Equal(t, "/dns/local/service/api/host-svc-80", key)
}

type fakeEtcdClient struct {
	grants, puts, renewals, deletes int
	lastKey, lastValue              string
	putErr, delErr                  error
	pingErr, renewErr, closeErr     error
	closed                          int
}

func (f *fakeEtcdClient) Put(_ context.Context, key, val string, _ ...clientv3.OpOption) (*clientv3.PutResponse, error) {
	f.puts++
	f.lastKey, f.lastValue = key, val
	return &clientv3.PutResponse{}, f.putErr
}

func (f *fakeEtcdClient) Delete(_ context.Context, key string, _ ...clientv3.OpOption) (*clientv3.DeleteResponse, error) {
	f.deletes++
	f.lastKey = key
	return &clientv3.DeleteResponse{}, f.delErr
}

func (f *fakeEtcdClient) Grant(_ context.Context, ttl int64) (*clientv3.LeaseGrantResponse, error) {
	f.grants++
	return &clientv3.LeaseGrantResponse{ID: clientv3.LeaseID(f.grants), TTL: ttl}, nil
}

func (f *fakeEtcdClient) KeepAliveOnce(_ context.Context, id clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error) {
	f.renewals++
	if f.renewErr != nil {
		return nil, f.renewErr
	}
	return &clientv3.LeaseKeepAliveResponse{ID: id, TTL: 30}, nil
}

func (f *fakeEtcdClient) Status(context.Context, string) (*clientv3.StatusResponse, error) {
	return &clientv3.StatusResponse{}, f.pingErr
}

func (f *fakeEtcdClient) Endpoints() []string { return []string{"127.0.0.1:2379"} }

func (f *fakeEtcdClient) Close() error {
	f.closed++
	return f.closeErr
}

func TestRegister_WritesSkyDNSRecord(t *testing.T) {
	c := &fakeEtcdClient{}
	a := &CoreDNSAdapter{client: c, prefix: "/skydns", zone: "service.local"}

	require.NoError(t, a.Register(newTestService("host1:whoami:8080", "whoami", "1.2.3.4", 8080)))

	assert.Equal(t, "/skydns/local/service/whoami/host1-whoami-8080", c.lastKey)
	assert.JSONEq(t, `{"host":"1.2.3.4","port":8080}`, c.lastValue)
	assert.Zero(t, c.grants, "no lease without a TTL")
}

func TestDeregister_DeletesKey(t *testing.T) {
	c := &fakeEtcdClient{}
	a := &CoreDNSAdapter{client: c, prefix: "/skydns", zone: "local"}

	require.NoError(t, a.Deregister(newTestService("h:web:80", "web", "1.2.3.4", 80)))
	assert.Equal(t, "/skydns/local/web/h-web-80", c.lastKey)

	c.delErr = errors.New("etcd unavailable")
	assert.Error(t, a.Deregister(newTestService("h:web:80", "web", "1.2.3.4", 80)))
}

func TestRefresh_WithTTLRenewsTheLease(t *testing.T) {
	register := func(t *testing.T, a *CoreDNSAdapter, svc *bridge.Service) { require.NoError(t, a.Register(svc)) }
	tests := map[string]struct {
		setup                           func(t *testing.T, a *CoreDNSAdapter, svc *bridge.Service)
		wantGrants, wantPuts, wantRenew int
	}{
		"lease granted at registration": {setup: register, wantGrants: 1, wantPuts: 1, wantRenew: 1},
		"no known lease (Registrator restarted)": {
			setup:      func(*testing.T, *CoreDNSAdapter, *bridge.Service) {},
			wantGrants: 1, wantPuts: 1,
		},
		"deregistered service": {
			setup: func(t *testing.T, a *CoreDNSAdapter, svc *bridge.Service) {
				register(t, a, svc)
				require.NoError(t, a.Deregister(svc))
			},
			wantGrants: 2, wantPuts: 2,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := &fakeEtcdClient{}
			a := &CoreDNSAdapter{client: c, prefix: "/skydns", zone: "local"}
			svc := newTestService("h:web:80", "web", "1.2.3.4", 80)
			svc.TTL = 30
			tt.setup(t, a, svc)

			require.NoError(t, a.Refresh(svc))

			assert.Equal(t, []int{tt.wantGrants, tt.wantPuts, tt.wantRenew}, []int{c.grants, c.puts, c.renewals}, "grants, puts, renewals")
		})
	}
}

func TestRefresh_WithoutTTLRewritesKey(t *testing.T) {
	c := &fakeEtcdClient{}
	a := &CoreDNSAdapter{client: c, prefix: "/skydns", zone: "local"}

	require.NoError(t, a.Refresh(newTestService("h:web:80", "web", "1.2.3.4", 80)))

	assert.Equal(t, 1, c.puts)
	assert.Zero(t, c.grants+c.renewals)
}

func TestNew_NormalizesZone(t *testing.T) {
	tests := map[string]string{
		"":               "local",
		"service.local":  "service.local",
		"service.local.": "service.local",
		".":              "local",
	}
	for zone, want := range tests {
		t.Run(zone, func(t *testing.T) {
			uri, err := url.Parse("coredns://127.0.0.1:1/skydns?zone=" + url.QueryEscape(zone))
			require.NoError(t, err)

			adapter, err := new(Factory).New(uri)
			require.NoError(t, err)
			a := adapter.(*CoreDNSAdapter)
			t.Cleanup(func() { _ = a.Close() })

			assert.Equal(t, want, a.zone)
			assert.NotContains(t, a.serviceKey(newTestService("h:web:80", "web", "1.2.3.4", 80)), "//")
		})
	}
}
