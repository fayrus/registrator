package etcd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestErrorsNameBackendAndAction(t *testing.T) {
	boom := errors.New("boom")
	withTTL := testService()
	withTTL.TTL = 30
	tests := map[string]struct {
		call func(*EtcdAdapter, *fakeEtcdClient) error
		want string
	}{
		"ping": {func(a *EtcdAdapter, c *fakeEtcdClient) error { c.pingErr = boom; return a.Ping() }, "etcd: ping: boom"},
		"register": {func(a *EtcdAdapter, c *fakeEtcdClient) error {
			c.putErr = boom
			return a.Register(testService())
		}, "etcd: register service: boom"},
		"register with lease": {func(a *EtcdAdapter, c *fakeEtcdClient) error {
			c.grantErr = boom
			return a.Register(withTTL)
		}, "etcd: register service: boom"},
		"deregister": {func(a *EtcdAdapter, c *fakeEtcdClient) error {
			c.delErr = boom
			return a.Deregister(testService())
		}, "etcd: deregister service: boom"},
		"refresh": {func(a *EtcdAdapter, c *fakeEtcdClient) error {
			require.NoError(t, a.Register(withTTL))
			c.renewErr = boom
			return a.Refresh(withTTL)
		}, "etcd: renew lease: boom"},
		"services": {func(a *EtcdAdapter, c *fakeEtcdClient) error {
			c.getErr = boom
			_, err := a.Services()
			return err
		}, "etcd: list services: boom"},
		"close": {func(a *EtcdAdapter, c *fakeEtcdClient) error { c.closeErr = boom; return a.Close() }, "etcd: close client: boom"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := &fakeEtcdClient{}
			err := tt.call(adapter(c), c)
			require.ErrorIs(t, err, boom)
			assert.EqualError(t, err, tt.want)
		})
	}
}
