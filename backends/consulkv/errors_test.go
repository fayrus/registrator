package consulkv

import (
	"errors"
	"testing"

	consulapi "github.com/hashicorp/consul/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingStatus struct{ err error }

func (f failingStatus) LeaderWithQueryOptions(*consulapi.QueryOptions) (string, error) {
	return "", f.err
}

func TestErrorsNameBackendAndAction(t *testing.T) {
	boom := errors.New("boom")
	tests := map[string]struct {
		call func(*ConsulKVAdapter) error
		want string
	}{
		"ping":       {func(a *ConsulKVAdapter) error { return a.Ping() }, "consulkv: ping: boom"},
		"register":   {func(a *ConsulKVAdapter) error { return a.Register(testSvc()) }, "consulkv: register service: boom"},
		"deregister": {func(a *ConsulKVAdapter) error { return a.Deregister(testSvc()) }, "consulkv: deregister service: boom"},
		"services": {func(a *ConsulKVAdapter) error {
			_, err := a.Services()
			return err
		}, "consulkv: list services: boom"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			a := adapter(&fakeKV{putErr: boom, delErr: boom, listErr: boom})
			a.status = failingStatus{err: boom}
			err := tt.call(a)
			require.ErrorIs(t, err, boom)
			assert.EqualError(t, err, tt.want)
		})
	}
}
