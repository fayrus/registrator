package consulkv

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fayrus/registrator/internal/bridge"
	"github.com/fayrus/registrator/internal/kvutil"
	consulapi "github.com/hashicorp/consul/api"
)

func init() {
	f := new(Factory)
	bridge.Register(f, "consulkv")
	bridge.Register(f, "consulkv-unix")
}

type kvStore interface {
	Put(p *consulapi.KVPair, q *consulapi.WriteOptions) (*consulapi.WriteMeta, error)
	Delete(key string, q *consulapi.WriteOptions) (*consulapi.WriteMeta, error)
	List(prefix string, q *consulapi.QueryOptions) (consulapi.KVPairs, *consulapi.QueryMeta, error)
}

// statusAPI is the part of the Consul status endpoint Ping uses.
type statusAPI interface {
	LeaderWithQueryOptions(q *consulapi.QueryOptions) (string, error)
}

// shortcut: fixed 10 s per call, no flag; add one if operators need to tune it.
const requestTimeout = 10 * time.Second

func (r *ConsulKVAdapter) context() (context.Context, context.CancelFunc) {
	timeout := r.timeout
	if timeout == 0 {
		timeout = requestTimeout
	}
	return context.WithTimeout(context.Background(), timeout)
}

func (r *ConsulKVAdapter) queryOptions() (*consulapi.QueryOptions, context.CancelFunc) {
	ctx, cancel := r.context()
	return (&consulapi.QueryOptions{}).WithContext(ctx), cancel
}

func (r *ConsulKVAdapter) writeOptions() (*consulapi.WriteOptions, context.CancelFunc) {
	ctx, cancel := r.context()
	return (&consulapi.WriteOptions{}).WithContext(ctx), cancel
}

type Factory struct{}

func (f *Factory) New(uri *url.URL) (bridge.RegistryAdapter, error) {
	config := consulapi.DefaultConfig()
	path := uri.Path
	if uri.Scheme == "consulkv-unix" {
		spl := strings.SplitN(uri.Path, ":", 2)
		if len(spl) != 2 {
			return nil, fmt.Errorf("consulkv: malformed consulkv-unix URI: expected /socket/path:/kv/path, got %q", uri.Path)
		}
		config.Address, path = "unix://"+spl[0], spl[1]
	} else if uri.Host != "" {
		config.Address = uri.Host
	}
	client, err := consulapi.NewClient(config)
	if err != nil {
		return nil, fmt.Errorf("consulkv: failed to create client: %w", err)
	}
	return &ConsulKVAdapter{kv: client.KV(), status: client.Status(), path: path}, nil
}

type ConsulKVAdapter struct {
	kv      kvStore
	status  statusAPI
	path    string
	timeout time.Duration // zero means requestTimeout; tests lower it
}

// Ping checks connectivity by retrieving the current Consul leader, so the
// startup retry (-retry-attempts) waits until Consul is reachable.
func (r *ConsulKVAdapter) Ping() error {
	q, cancel := r.queryOptions()
	defer cancel()
	leader, err := r.status.LeaderWithQueryOptions(q)
	if err != nil {
		return fmt.Errorf("consulkv: ping: %w", err)
	}
	log.Println("consulkv: current leader", leader)
	return nil
}

func (r *ConsulKVAdapter) Register(service *bridge.Service) error {
	path := r.servicePrefix() + service.Name + "/" + service.ID
	port := strconv.Itoa(service.Port)
	addr := net.JoinHostPort(service.IP, port)
	w, cancel := r.writeOptions()
	defer cancel()
	_, err := r.kv.Put(&consulapi.KVPair{Key: path, Value: []byte(addr)}, w)
	if err != nil {
		log.Println("consulkv: failed to register service:", err)
		return fmt.Errorf("consulkv: register service: %w", err)
	}
	return nil
}

func (r *ConsulKVAdapter) Deregister(service *bridge.Service) error {
	path := r.servicePrefix() + service.Name + "/" + service.ID
	w, cancel := r.writeOptions()
	defer cancel()
	_, err := r.kv.Delete(path, w)
	if err != nil {
		log.Println("consulkv: failed to deregister service:", err)
		return fmt.Errorf("consulkv: deregister service: %w", err)
	}
	return nil
}

func (r *ConsulKVAdapter) Refresh(_ *bridge.Service) error {
	return nil
}

func (r *ConsulKVAdapter) Services() ([]*bridge.Service, error) {
	prefix := r.servicePrefix()
	q, cancel := r.queryOptions()
	defer cancel()
	pairs, _, err := r.kv.List(prefix, q)
	if err != nil {
		return []*bridge.Service{}, fmt.Errorf("consulkv: list services: %w", err)
	}
	services := make([]*bridge.Service, 0, len(pairs))
	for _, pair := range pairs {
		service, ok := kvutil.ServiceFromKV(prefix, pair.Key, string(pair.Value))
		if ok {
			services = append(services, service)
		}
	}
	return services, nil
}

func (r *ConsulKVAdapter) servicePrefix() string {
	return strings.TrimPrefix(r.path, "/") + "/"
}
