package coredns

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"github.com/fayrus/registrator/internal/bridge"
	"github.com/fayrus/registrator/internal/etcdtls"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func init() {
	bridge.Register(new(Factory), "coredns")
}

const requestTimeout = 5 * time.Second

type Factory struct{}

func (f *Factory) New(uri *url.URL) (bridge.RegistryAdapter, error) {
	zone := strings.Trim(uri.Query().Get("zone"), ".") // FQDN form: a trailing dot would leave an empty key segment
	if zone == "" {
		zone = "local"
	}

	prefix := uri.Path
	if prefix == "" || prefix == "/" {
		prefix = "/skydns"
	}

	client, err := etcdtls.NewClient(uri.Host)
	if err != nil {
		return nil, fmt.Errorf("coredns: %w", err)
	}

	log.Printf("coredns: using zone=%q prefix=%q", zone, prefix) //nolint:gosec // G706: %q escapes control characters
	return &CoreDNSAdapter{client: client, prefix: prefix, zone: zone}, nil
}

type etcdClient interface {
	Put(ctx context.Context, key, val string, opts ...clientv3.OpOption) (*clientv3.PutResponse, error)
	Delete(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.DeleteResponse, error)
	Grant(ctx context.Context, ttl int64) (*clientv3.LeaseGrantResponse, error)
	KeepAliveOnce(ctx context.Context, id clientv3.LeaseID) (*clientv3.LeaseKeepAliveResponse, error)
	Status(ctx context.Context, endpoint string) (*clientv3.StatusResponse, error)
	Endpoints() []string
	Close() error
}

type CoreDNSAdapter struct {
	client etcdClient
	prefix string
	zone   string
	leases etcdtls.Leases
}

// Close releases the etcd client and its connections.
func (r *CoreDNSAdapter) Close() error {
	if err := r.client.Close(); err != nil {
		return fmt.Errorf("coredns: close client: %w", err)
	}
	return nil
}

// skydnsRecord is the JSON value stored in etcd for CoreDNS etcd plugin.
type skydnsRecord struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// serviceKey builds the etcd key in SkyDNS format:
// <prefix>/<reversed-zone>/<service-name>/<service-id>
func (r *CoreDNSAdapter) serviceKey(service *bridge.Service) string {
	reversedZone := reverseDomain(r.zone)
	// sanitize service ID — replace colons and dots with dashes for valid DNS labels
	safeID := strings.NewReplacer(":", "-", ".", "-").Replace(service.ID)
	return fmt.Sprintf("%s/%s/%s/%s", r.prefix, reversedZone, service.Name, safeID)
}

func reverseDomain(domain string) string {
	parts := strings.Split(domain, ".")
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, "/")
}

func (r *CoreDNSAdapter) Ping() error {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	if _, err := r.client.Status(ctx, r.client.Endpoints()[0]); err != nil {
		return fmt.Errorf("coredns: ping: %w", err)
	}
	return nil
}

func (r *CoreDNSAdapter) Register(service *bridge.Service) error {
	key := r.serviceKey(service)
	record := skydnsRecord{Host: service.IP, Port: service.Port}
	value, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("coredns: encode record: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()

	if service.TTL > 0 {
		err = r.leases.Put(ctx, r.client, key, string(value), int64(service.TTL))
	} else {
		_, err = r.client.Put(ctx, key, string(value))
	}

	if err != nil {
		log.Println("coredns: failed to register service:", err)
		return fmt.Errorf("coredns: register service: %w", err)
	}
	return nil
}

func (r *CoreDNSAdapter) Deregister(service *bridge.Service) error {
	key := r.serviceKey(service)
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	_, err := r.client.Delete(ctx, key)
	if err != nil {
		log.Println("coredns: failed to deregister service:", err)
		return fmt.Errorf("coredns: deregister service: %w", err)
	}
	r.leases.Forget(key)
	return nil
}

// Refresh renews the service's lease and registers it again only when no live lease is known.
func (r *CoreDNSAdapter) Refresh(service *bridge.Service) error {
	if service.TTL <= 0 {
		return r.Register(service)
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	renewed, err := r.leases.Renew(ctx, r.client, r.serviceKey(service))
	if err != nil {
		return fmt.Errorf("coredns: renew lease: %w", err)
	}
	if renewed {
		return nil
	}
	return r.Register(service)
}

func (r *CoreDNSAdapter) Services() ([]*bridge.Service, error) {
	return []*bridge.Service{}, nil
}
