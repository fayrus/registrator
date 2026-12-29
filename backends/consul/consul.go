package consul

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fayrus/registrator/internal/bridge"
	"github.com/google/shlex"
	consulapi "github.com/hashicorp/consul/api"
	"github.com/hashicorp/go-cleanhttp"
)

const DefaultInterval = "10s"

// shortcut: fixed 10 s per call, no flag; add one if operators need to tune it.
const requestTimeout = 10 * time.Second

func (r *ConsulAdapter) context() (context.Context, context.CancelFunc) {
	timeout := r.timeout
	if timeout == 0 {
		timeout = requestTimeout
	}
	return context.WithTimeout(context.Background(), timeout)
}

func (r *ConsulAdapter) queryOptions() (*consulapi.QueryOptions, context.CancelFunc) {
	ctx, cancel := r.context()
	return (&consulapi.QueryOptions{}).WithContext(ctx), cancel
}

func init() {
	f := new(Factory)
	bridge.Register(f, "consul")
	bridge.Register(f, "consul-tls")
	bridge.Register(f, "consul-unix")
}

func (r *ConsulAdapter) interpolateService(script string, service *bridge.Service) string {
	withIP := strings.ReplaceAll(script, "$SERVICE_IP", service.IP)
	withPort := strings.ReplaceAll(withIP, "$SERVICE_PORT", strconv.Itoa(service.Port))
	return withPort
}

type Factory struct{}

func (f *Factory) New(uri *url.URL) (bridge.RegistryAdapter, error) {
	config := consulapi.DefaultConfig()
	switch {
	case uri.Scheme == "consul-unix":
		config.Address = strings.TrimPrefix(uri.String(), "consul-")
	case uri.Scheme == "consul-tls":
		tlsConfigDesc := &consulapi.TLSConfig{
			Address:            uri.Host,
			CAFile:             os.Getenv("CONSUL_CACERT"),
			CertFile:           os.Getenv("CONSUL_CLIENT_CERT"),
			KeyFile:            os.Getenv("CONSUL_CLIENT_KEY"),
			InsecureSkipVerify: false,
		}
		tlsConfig, err := consulapi.SetupTLSConfig(tlsConfigDesc)
		if err != nil {
			return nil, fmt.Errorf("consul: failed to set up TLS config: %w", err)
		}
		config.Scheme = "https"
		transport := cleanhttp.DefaultPooledTransport()
		transport.TLSClientConfig = tlsConfig
		config.Transport = transport
		config.Address = uri.Host
	case uri.Host != "":
		config.Address = uri.Host
	}
	client, err := consulapi.NewClient(config)
	if err != nil {
		return nil, fmt.Errorf("consul: failed to create client: %w", err)
	}
	return &ConsulAdapter{client: client}, nil
}

type ConsulAdapter struct {
	client  *consulapi.Client
	timeout time.Duration // zero means requestTimeout; tests lower it
}

// Ping will try to connect to consul by attempting to retrieve the current leader.
func (r *ConsulAdapter) Ping() error {
	q, cancel := r.queryOptions()
	defer cancel()
	leader, err := r.client.Status().LeaderWithQueryOptions(q)
	if err != nil {
		return fmt.Errorf("consul: ping: %w", err)
	}
	log.Println("consul: current leader ", leader)

	return nil
}

func (r *ConsulAdapter) Register(service *bridge.Service) error {
	registration := new(consulapi.AgentServiceRegistration)
	registration.ID = service.ID
	registration.Name = service.Name
	registration.Port = service.Port
	registration.Tags = service.Tags
	registration.Address = service.IP
	registration.Check = r.buildCheck(service)
	registration.Meta = service.Attrs
	if service.Attrs["enable_tag_override"] == "true" {
		registration.EnableTagOverride = true
	}
	ctx, cancel := r.context()
	defer cancel()
	if err := r.client.Agent().ServiceRegisterOpts(registration, consulapi.ServiceRegisterOpts{}.WithContext(ctx)); err != nil {
		return fmt.Errorf("consul: register service: %w", err)
	}
	return nil
}

func (r *ConsulAdapter) buildCheck(service *bridge.Service) *consulapi.AgentServiceCheck {
	check := new(consulapi.AgentServiceCheck)
	if status := service.Attrs["check_initial_status"]; status != "" {
		check.Status = status
	}
	if !r.applyCheckType(service, check) {
		return nil
	}
	applyCheckCommonSettings(service, check)
	return check
}

// applyCheckType sets the check type on check based on service attributes.
// Returns false if no valid check type is found or the configuration is invalid.
func (r *ConsulAdapter) applyCheckType(service *bridge.Service, check *consulapi.AgentServiceCheck) bool {
	if path := service.Attrs["check_http"]; path != "" {
		check.HTTP = fmt.Sprintf("http://%s:%d%s", service.IP, service.Port, path)
		if method := service.Attrs["check_http_method"]; method != "" {
			check.Method = method
		}
		return true
	}
	if path := service.Attrs["check_https"]; path != "" {
		check.HTTP = fmt.Sprintf("https://%s:%d%s", service.IP, service.Port, path)
		if method := service.Attrs["check_https_method"]; method != "" {
			check.Method = method
		}
		return true
	}
	if cmd := service.Attrs["check_cmd"]; cmd != "" {
		check.Args = []string{"check-cmd", service.Origin.ContainerID[:12], service.Origin.ExposedPort, cmd}
		return true
	}
	if script := service.Attrs["check_script"]; script != "" {
		args, err := shlex.Split(r.interpolateService(script, service))
		if err != nil {
			log.Printf("consul: failed to parse check_script %q: %v", script, err)
			return false
		}
		if len(args) == 0 {
			return false
		}
		check.Args = args
		return true
	}
	if ttl := service.Attrs["check_ttl"]; ttl != "" {
		check.TTL = ttl
		return true
	}
	if service.Attrs["check_tcp"] != "" {
		check.TCP = fmt.Sprintf("%s:%d", service.IP, service.Port)
		return true
	}
	if service.Attrs["check_grpc"] != "" {
		check.GRPC = fmt.Sprintf("%s:%d", service.IP, service.Port)
		check.GRPCUseTLS = service.Attrs["check_grpc_use_tls"] != ""
		return true
	}
	return false
}

// applyCheckCommonSettings sets interval, timeout, TLS, and deregister settings on check.
func applyCheckCommonSettings(service *bridge.Service, check *consulapi.AgentServiceCheck) {
	if len(check.Args) != 0 || check.HTTP != "" || check.TCP != "" || check.GRPC != "" {
		if interval := service.Attrs["check_interval"]; interval != "" {
			check.Interval = interval
		} else {
			check.Interval = DefaultInterval
		}
		if timeout := service.Attrs["check_timeout"]; timeout != "" {
			check.Timeout = timeout
		}
		if service.Attrs["check_tls_skip_verify"] != "" {
			check.TLSSkipVerify = true
		}
	}
	if deregisterAfter := service.Attrs["check_deregister_after"]; deregisterAfter != "" {
		check.DeregisterCriticalServiceAfter = deregisterAfter
	}
}

func (r *ConsulAdapter) Deregister(service *bridge.Service) error {
	q, cancel := r.queryOptions()
	defer cancel()
	if err := r.client.Agent().ServiceDeregisterOpts(service.ID, q); err != nil {
		return fmt.Errorf("consul: deregister service: %w", err)
	}
	return nil
}

func (r *ConsulAdapter) Refresh(_ *bridge.Service) error {
	return nil
}

func (r *ConsulAdapter) Services() ([]*bridge.Service, error) {
	q, cancel := r.queryOptions()
	defer cancel()
	services, err := r.client.Agent().ServicesWithFilterOpts("", q)
	if err != nil {
		return []*bridge.Service{}, fmt.Errorf("consul: list services: %w", err)
	}
	out := make([]*bridge.Service, len(services))
	i := 0
	for _, v := range services {
		s := &bridge.Service{
			ID:   v.ID,
			Name: v.Service,
			Port: v.Port,
			Tags: v.Tags,
			IP:   v.Address,
		}
		out[i] = s
		i++
	}
	return out, nil
}
