package etcdtls

import (
	"context"
	"errors"
	"sync"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// LeaseClient is the part of the etcd client that TTL registrations use.
type LeaseClient interface {
	Grant(ctx context.Context, ttl int64) (*clientv3.LeaseGrantResponse, error)
	KeepAliveOnce(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error)
	Put(ctx context.Context, key, val string, opts ...clientv3.OpOption) (*clientv3.PutResponse, error)
}

// Leases remembers each key's lease so refreshes renew it; callers serialize calls per key (the bridge's service lock).
type Leases struct {
	mu  sync.Mutex
	ids map[string]clientv3.LeaseID
}

// Put writes key with a lease of ttl seconds, renewing and reusing the key's lease while it is alive.
func (l *Leases) Put(ctx context.Context, c LeaseClient, key, val string, ttl int64) error {
	if id, ok := l.lookup(key); ok {
		_, err := c.KeepAliveOnce(ctx, id)
		if err == nil {
			_, err = c.Put(ctx, key, val, clientv3.WithLease(id))
		}
		if !errors.Is(err, rpctypes.ErrLeaseNotFound) {
			return err
		}
		l.Forget(key)
	}
	lease, err := c.Grant(ctx, ttl)
	if err != nil {
		return err
	}
	if _, err := c.Put(ctx, key, val, clientv3.WithLease(lease.ID)); err != nil {
		return err
	}
	l.remember(key, lease.ID)
	return nil
}

// Renew extends the key's lease; renewed is false without error when no live lease is known.
func (l *Leases) Renew(ctx context.Context, c LeaseClient, key string) (renewed bool, err error) {
	id, ok := l.lookup(key)
	if !ok {
		return false, nil
	}
	if _, err := c.KeepAliveOnce(ctx, id); err != nil {
		if errors.Is(err, rpctypes.ErrLeaseNotFound) {
			l.Forget(key)
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Forget drops the key's lease, which then expires on its own.
func (l *Leases) Forget(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.ids, key)
}

func (l *Leases) lookup(key string) (clientv3.LeaseID, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	id, ok := l.ids[key]
	return id, ok
}

func (l *Leases) remember(key string, id clientv3.LeaseID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ids == nil {
		l.ids = make(map[string]clientv3.LeaseID)
	}
	l.ids[key] = id
}
