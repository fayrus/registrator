package coredns

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestErrorsNameBackendAndAction(t *testing.T) {
	boom := errors.New("boom")
	withTTL := newTestService("h:web:80", "web", "1.2.3.4", 80)
	withTTL.TTL = 30
	tests := map[string]struct {
		call func(*CoreDNSAdapter, *fakeEtcdClient) error
		want string
	}{
		"ping": {func(a *CoreDNSAdapter, c *fakeEtcdClient) error { c.pingErr = boom; return a.Ping() }, "coredns: ping: boom"},
		"register": {func(a *CoreDNSAdapter, c *fakeEtcdClient) error {
			c.putErr = boom
			return a.Register(newTestService("h:web:80", "web", "1.2.3.4", 80))
		}, "coredns: register service: boom"},
		"deregister": {func(a *CoreDNSAdapter, c *fakeEtcdClient) error {
			c.delErr = boom
			return a.Deregister(newTestService("h:web:80", "web", "1.2.3.4", 80))
		}, "coredns: deregister service: boom"},
		"refresh": {func(a *CoreDNSAdapter, c *fakeEtcdClient) error {
			require.NoError(t, a.Register(withTTL))
			c.renewErr = boom
			return a.Refresh(withTTL)
		}, "coredns: renew lease: boom"},
		"close": {func(a *CoreDNSAdapter, c *fakeEtcdClient) error { c.closeErr = boom; return a.Close() }, "coredns: close client: boom"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := &fakeEtcdClient{}
			err := tt.call(&CoreDNSAdapter{client: c, prefix: "/skydns", zone: "local"}, c)
			require.ErrorIs(t, err, boom)
			assert.EqualError(t, err, tt.want)
		})
	}
}
