package etcdtls

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type fakeLeaseClient struct {
	nextID       clientv3.LeaseID
	grants       []int64
	keepAlives   []clientv3.LeaseID
	puts         []string
	grantErr     error
	keepAliveErr error
	putErrs      []error // consumed one per Put
}

func (f *fakeLeaseClient) Grant(_ context.Context, ttl int64) (*clientv3.LeaseGrantResponse, error) {
	f.grants = append(f.grants, ttl)
	if f.grantErr != nil {
		return nil, f.grantErr
	}
	f.nextID++
	return &clientv3.LeaseGrantResponse{ID: f.nextID, TTL: ttl}, nil
}

func (f *fakeLeaseClient) KeepAliveOnce(_ context.Context, id clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error) {
	f.keepAlives = append(f.keepAlives, id)
	if f.keepAliveErr != nil {
		return nil, f.keepAliveErr
	}
	return &clientv3.LeaseKeepAliveResponse{ID: id, TTL: 30}, nil
}

func (f *fakeLeaseClient) Put(_ context.Context, key, _ string, _ ...clientv3.OpOption) (*clientv3.PutResponse, error) {
	f.puts = append(f.puts, key)
	if len(f.putErrs) > 0 {
		err := f.putErrs[0]
		f.putErrs = f.putErrs[1:]
		return nil, err
	}
	return &clientv3.PutResponse{}, nil
}

func TestLeases_PutGrantsOnceAndRenewsAfterwards(t *testing.T) {
	c := &fakeLeaseClient{}
	var l Leases

	require.NoError(t, l.Put(context.Background(), c, "/k", "v", 30))
	require.NoError(t, l.Put(context.Background(), c, "/k", "v", 30))

	assert.Equal(t, []int64{30}, c.grants, "the second Put reuses the lease")
	assert.Equal(t, []clientv3.LeaseID{1}, c.keepAlives, "the reused lease is renewed")
	assert.Equal(t, []string{"/k", "/k"}, c.puts)
}

func TestLeases_PutReplacesExpiredLease(t *testing.T) {
	tests := map[string]func(c *fakeLeaseClient){
		"keep-alive reports it": func(c *fakeLeaseClient) { c.keepAliveErr = rpctypes.ErrLeaseNotFound },
		"put reports it":        func(c *fakeLeaseClient) { c.putErrs = []error{rpctypes.ErrLeaseNotFound} },
	}
	for name, expire := range tests {
		t.Run(name, func(t *testing.T) {
			c := &fakeLeaseClient{}
			var l Leases
			require.NoError(t, l.Put(context.Background(), c, "/k", "v", 30))
			expire(c)

			require.NoError(t, l.Put(context.Background(), c, "/k", "v", 30))

			assert.Equal(t, []int64{30, 30}, c.grants, "an expired lease is replaced")
			c.keepAliveErr = nil
			renewed, err := l.Renew(context.Background(), c, "/k")
			require.NoError(t, err)
			assert.True(t, renewed)
			assert.Equal(t, clientv3.LeaseID(2), c.keepAlives[len(c.keepAlives)-1], "the new lease is remembered")
		})
	}
}

func TestLeases_PutReturnsErrors(t *testing.T) {
	failure := errors.New("etcd unavailable")
	tests := map[string]struct {
		setup     func(c *fakeLeaseClient, l *Leases)
		wantGrant int
	}{
		"grant fails": {
			setup:     func(c *fakeLeaseClient, _ *Leases) { c.grantErr = failure },
			wantGrant: 1,
		},
		"put after grant fails": {
			setup:     func(c *fakeLeaseClient, _ *Leases) { c.putErrs = []error{failure} },
			wantGrant: 1,
		},
		"keep-alive of a known lease fails": {
			setup: func(c *fakeLeaseClient, l *Leases) {
				require.NoError(t, l.Put(context.Background(), c, "/k", "v", 30))
				c.keepAliveErr = failure
			},
			wantGrant: 1, // no new lease for a transient error
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := &fakeLeaseClient{}
			var l Leases
			tt.setup(c, &l)

			assert.ErrorIs(t, l.Put(context.Background(), c, "/k", "v", 30), failure)
			assert.Len(t, c.grants, tt.wantGrant)
		})
	}
}

func TestLeases_PutForgetsLeaseWhenWriteFails(t *testing.T) {
	c := &fakeLeaseClient{putErrs: []error{errors.New("put failed")}}
	var l Leases

	require.Error(t, l.Put(context.Background(), c, "/k", "v", 30))

	renewed, err := l.Renew(context.Background(), c, "/k")
	require.NoError(t, err)
	assert.False(t, renewed, "a lease whose key was not written is not reused")
	assert.Empty(t, c.keepAlives)
}

func TestLeases_Renew(t *testing.T) {
	failure := errors.New("etcd unavailable")
	tests := map[string]struct {
		known        bool
		keepAliveErr error
		wantRenewed  bool
		wantErr      error
		wantForgot   bool
	}{
		"unknown key":     {known: false},
		"live lease":      {known: true, wantRenewed: true},
		"expired lease":   {known: true, keepAliveErr: rpctypes.ErrLeaseNotFound, wantForgot: true},
		"transient error": {known: true, keepAliveErr: failure, wantErr: failure},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := &fakeLeaseClient{}
			var l Leases
			if tt.known {
				require.NoError(t, l.Put(context.Background(), c, "/k", "v", 30))
			}
			c.keepAliveErr = tt.keepAliveErr

			renewed, err := l.Renew(context.Background(), c, "/k")

			assert.Equal(t, tt.wantRenewed, renewed)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Len(t, c.grants, map[bool]int{true: 1, false: 0}[tt.known], "Renew never grants")
			assert.Len(t, c.puts, map[bool]int{true: 1, false: 0}[tt.known], "Renew never writes the key")
			if tt.known {
				c.keepAliveErr = nil
				again, _ := l.Renew(context.Background(), c, "/k")
				assert.Equal(t, !tt.wantForgot, again, "an expired lease is forgotten, others are kept")
			}
		})
	}
}

func TestLeases_Forget(t *testing.T) {
	c := &fakeLeaseClient{}
	var l Leases
	require.NoError(t, l.Put(context.Background(), c, "/k", "v", 30))

	l.Forget("/k")

	renewed, err := l.Renew(context.Background(), c, "/k")
	require.NoError(t, err)
	assert.False(t, renewed)
}
