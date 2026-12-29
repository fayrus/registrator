package zookeeper

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"path"
	"strconv"
	"time"

	"github.com/fayrus/registrator/internal/bridge"
	"github.com/samuel/go-zookeeper/zk"
)

func init() {
	bridge.Register(new(Factory), "zookeeper")
}

type zkClient interface {
	Exists(path string) (bool, *zk.Stat, error)
	Create(path string, data []byte, flags int32, acl []zk.ACL) (string, error)
	Set(path string, data []byte, version int32) (*zk.Stat, error)
	Delete(path string, version int32) error
	Children(path string) ([]string, *zk.Stat, error)
	Get(path string) ([]byte, *zk.Stat, error)
	Close()
}

func zkConnect(servers []string, timeout time.Duration) (zkClient, error) {
	c, _, err := zk.Connect(servers, timeout)
	if err != nil {
		return nil, err
	}
	return c, nil
}

const connectTimeout = 10 * time.Second

type Factory struct {
	connect func(servers []string, timeout time.Duration) (zkClient, error) // nil means zkConnect; tests fake it
}

func (f *Factory) New(uri *url.URL) (bridge.RegistryAdapter, error) {
	connect := f.connect
	if connect == nil {
		connect = zkConnect
	}
	c, err := connect([]string{uri.Host}, connectTimeout)
	if err != nil {
		return nil, fmt.Errorf("zookeeper: connect: %w", err)
	}
	if err := ensurePath(c, uri.Path); err != nil {
		c.Close()
		return nil, fmt.Errorf("zookeeper: create base path %q: %w", uri.Path, err)
	}
	return &ZkAdapter{client: c, path: uri.Path}, nil
}

func ensurePath(c zkClient, p string) error {
	exists, _, err := c.Exists(p)
	if err != nil || exists {
		return err
	}
	_, err = c.Create(p, []byte{}, 0, zk.WorldACL(zk.PermAll))
	return err
}

// Close releases the ZooKeeper connection.
func (r *ZkAdapter) Close() error {
	r.client.Close()
	return nil
}

type ZkAdapter struct {
	client zkClient
	path   string
}

type ZnodeBody struct {
	ID          string
	Name        string
	IP          string
	PublicPort  int
	PrivatePort int
	ContainerID string
	Tags        []string
	Attrs       map[string]string
}

func (r *ZkAdapter) Register(service *bridge.Service) error {
	privatePort, _ := strconv.Atoi(service.Origin.ExposedPort)
	publicPortString := strconv.Itoa(service.Port)
	acl := zk.WorldACL(zk.PermAll)
	basePath := r.servicePath(service.Name)

	exists, _, err := r.client.Exists(basePath)
	if err != nil {
		return fmt.Errorf("zookeeper: check service path %q: %w", basePath, err)
	}
	if !exists {
		_, err = r.client.Create(basePath, []byte{}, 0, acl)
		if err != nil {
			return fmt.Errorf("zookeeper: create service path %q: %w", basePath, err)
		}
	}

	zbody := &ZnodeBody{ID: service.ID, Name: service.Name, IP: service.IP, PublicPort: service.Port, PrivatePort: privatePort, Tags: service.Tags, Attrs: service.Attrs, ContainerID: service.Origin.ContainerID}
	body, err := json.Marshal(zbody)
	if err != nil {
		return fmt.Errorf("zookeeper: encode node: %w", err)
	}

	path := basePath + "/" + service.IP + ":" + publicPortString
	nodeExists, _, err := r.client.Exists(path)
	if err != nil {
		return fmt.Errorf("zookeeper: check node %q: %w", path, err)
	}
	if nodeExists {
		if _, err := r.client.Set(path, body, -1); err != nil {
			return fmt.Errorf("zookeeper: update node %q: %w", path, err)
		}
		return nil
	}
	if _, err := r.client.Create(path, body, 0, acl); err != nil {
		return fmt.Errorf("zookeeper: create node %q: %w", path, err)
	}
	return nil
}

func (r *ZkAdapter) Ping() error {
	_, _, err := r.client.Exists("/")
	if err != nil {
		log.Println("zookeeper: error on ping check for Exists(/): ", err)
		return fmt.Errorf("zookeeper: ping: %w", err)
	}
	return nil
}

func (r *ZkAdapter) Deregister(service *bridge.Service) error {
	basePath := r.servicePath(service.Name)
	publicPortString := strconv.Itoa(service.Port)
	servicePortPath := basePath + "/" + service.IP + ":" + publicPortString

	if err := r.client.Delete(servicePortPath, -1); err != nil {
		return fmt.Errorf("zookeeper: delete node %q: %w", servicePortPath, err)
	}

	children, _, err := r.client.Children(basePath)
	if err != nil {
		return fmt.Errorf("zookeeper: list nodes %q: %w", basePath, err)
	}
	if len(children) == 0 {
		if err := r.client.Delete(basePath, -1); err != nil {
			log.Println("zookeeper: failed to delete service path:", err)
			return fmt.Errorf("zookeeper: delete service path %q: %w", basePath, err)
		}
	}
	return nil
}

func (r *ZkAdapter) Refresh(service *bridge.Service) error {
	return r.Register(service)
}

func (r *ZkAdapter) Services() ([]*bridge.Service, error) {
	serviceNames, _, err := r.client.Children(r.path)
	if err != nil {
		return []*bridge.Service{}, fmt.Errorf("zookeeper: list services %q: %w", r.path, err)
	}
	services := make([]*bridge.Service, 0)
	for _, serviceName := range serviceNames {
		basePath := r.servicePath(serviceName)
		serviceNodes, _, err := r.client.Children(basePath)
		if err != nil {
			return []*bridge.Service{}, fmt.Errorf("zookeeper: list nodes %q: %w", basePath, err)
		}
		for _, serviceNode := range serviceNodes {
			nodePath := path.Join(basePath, serviceNode)
			body, _, err := r.client.Get(nodePath)
			if err != nil {
				return []*bridge.Service{}, fmt.Errorf("zookeeper: read node %q: %w", nodePath, err)
			}
			service, ok := serviceFromZnode(body)
			if ok {
				services = append(services, service)
			}
		}
	}
	return services, nil
}

func (r *ZkAdapter) servicePath(serviceName string) string {
	if r.path == "/" {
		return r.path + serviceName
	}
	return r.path + "/" + serviceName
}

func serviceFromZnode(body []byte) (*bridge.Service, bool) {
	var zbody ZnodeBody
	if err := json.Unmarshal(body, &zbody); err != nil {
		return nil, false
	}
	if zbody.ID == "" || zbody.Name == "" || zbody.IP == "" || zbody.PublicPort <= 0 {
		return nil, false
	}
	return &bridge.Service{
		ID:    zbody.ID,
		Name:  zbody.Name,
		IP:    zbody.IP,
		Port:  zbody.PublicPort,
		Tags:  zbody.Tags,
		Attrs: zbody.Attrs,
	}, true
}
