package etcdlegacy

import (
	"errors"
	"testing"

	"github.com/fayrus/registrator/internal/bridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestErrorsNameBackendAndAction(t *testing.T) {
	boom := errors.New("boom")
	svc := &bridge.Service{Name: "web", ID: "web-1", IP: "10.0.0.1", Port: 8080}
	tests := map[string]struct {
		call func(*EtcdAdapter) error
		want string
	}{
		"ping":       {func(a *EtcdAdapter) error { return a.Ping() }, "etcd-legacy: ping: boom"},
		"register":   {func(a *EtcdAdapter) error { return a.Register(svc) }, "etcd-legacy: register service: boom"},
		"refresh":    {func(a *EtcdAdapter) error { return a.Refresh(svc) }, "etcd-legacy: register service: boom"},
		"deregister": {func(a *EtcdAdapter) error { return a.Deregister(svc) }, "etcd-legacy: deregister service: boom"},
		"services v2": {func(a *EtcdAdapter) error {
			_, err := a.Services()
			return err
		}, "etcd-legacy: list services: boom"},
		"services v0": {func(*EtcdAdapter) error {
			_, err := (&EtcdAdapter{client: &fakeV0Client{getErr: boom}, path: "/services"}).Services()
			return err
		}, "etcd-legacy: list services: boom"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			a := &EtcdAdapter{
				client2: &fakeV2Client{getErr: boom, setErr: boom, delErr: boom, sendErr: boom},
				path:    "/services",
			}
			err := tt.call(a)
			require.ErrorIs(t, err, boom)
			assert.EqualError(t, err, tt.want)
		})
	}
}
