package etcd

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/url"
	"strconv"
	"time"

	"github.com/fayrus/registrator/internal/bridge"
	"github.com/fayrus/registrator/internal/etcdtls"
	"github.com/fayrus/registrator/internal/kvutil"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func init() {
	bridge.Register(new(Factory), "etcd")
}

const requestTimeout = 5 * time.Second

type Factory struct{}

func (f *Factory) New(uri *url.URL) (bridge.RegistryAdapter, error) {
	client, err := etcdtls.NewClient(uri.Host)
	if err != nil {
		return nil, fmt.Errorf("etcd: %w", err)
	}
	return &EtcdAdapter{client: client, path: uri.Path}, nil
}

type etcdClient interface {
	Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error)
	Put(ctx context.Context, key, val string, opts ...clientv3.OpOption) (*clientv3.PutResponse, error)
	Delete(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.DeleteResponse, error)
	Grant(ctx context.Context, ttl int64) (*clientv3.LeaseGrantResponse, error)
	KeepAliveOnce(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error)
	Status(ctx context.Context, endpoint string) (*clientv3.StatusResponse, error)
	Endpoints() []string
	Close() error
}

type EtcdAdapter struct {
	client etcdClient
	path   string
	leases etcdtls.Leases
}

func (r *EtcdAdapter) Ping() error {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	if _, err := r.client.Status(ctx, r.client.Endpoints()[0]); err != nil {
		return fmt.Errorf("etcd: ping: %w", err)
	}
	return nil
}

// Close releases the etcd client and its connections.
func (r *EtcdAdapter) Close() error {
	if err := r.client.Close(); err != nil {
		return fmt.Errorf("etcd: close client: %w", err)
	}
	return nil
}

func (r *EtcdAdapter) serviceKey(service *bridge.Service) string {
	return r.path + "/" + service.Name + "/" + service.ID
}

func (r *EtcdAdapter) Register(service *bridge.Service) error {
	key := r.serviceKey(service)
	value := net.JoinHostPort(service.IP, strconv.Itoa(service.Port))

	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	var err error
	if service.TTL > 0 {
		err = r.leases.Put(ctx, r.client, key, value, int64(service.TTL))
	} else {
		_, err = r.client.Put(ctx, key, value)
	}

	if err != nil {
		log.Println("etcd: failed to register service:", err)
		return fmt.Errorf("etcd: register service: %w", err)
	}
	return nil
}

func (r *EtcdAdapter) Deregister(service *bridge.Service) error {
	key := r.serviceKey(service)

	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	_, err := r.client.Delete(ctx, key)
	if err != nil {
		log.Println("etcd: failed to deregister service:", err)
		return fmt.Errorf("etcd: deregister service: %w", err)
	}
	r.leases.Forget(key)
	return nil
}

// Refresh renews the service's lease and registers it again only when no live lease is known.
func (r *EtcdAdapter) Refresh(service *bridge.Service) error {
	if service.TTL <= 0 {
		return r.Register(service)
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	renewed, err := r.leases.Renew(ctx, r.client, r.serviceKey(service))
	if err != nil {
		return fmt.Errorf("etcd: renew lease: %w", err)
	}
	if renewed {
		return nil
	}
	return r.Register(service)
}

func (r *EtcdAdapter) Services() ([]*bridge.Service, error) {
	prefix := r.servicePrefix()
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	res, err := r.client.Get(ctx, prefix, clientv3.WithPrefix())
	if err != nil {
		return []*bridge.Service{}, fmt.Errorf("etcd: list services: %w", err)
	}
	services := make([]*bridge.Service, 0, len(res.Kvs))
	for _, kv := range res.Kvs {
		service, ok := kvutil.ServiceFromKV(prefix, string(kv.Key), string(kv.Value))
		if ok {
			services = append(services, service)
		}
	}
	return services, nil
}

func (r *EtcdAdapter) servicePrefix() string {
	return r.path + "/"
}
