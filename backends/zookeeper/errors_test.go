package zookeeper

import (
	"errors"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/fayrus/registrator/internal/bridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestErrorsNameBackendAndAction(t *testing.T) {
	boom := errors.New("boom")
	svc := &bridge.Service{Name: "web", ID: "web-1", IP: "10.0.0.1", Port: 8080, Origin: bridge.ServicePort{ExposedPort: "80"}}
	const base, node = "/services/web", "/services/web/10.0.0.1:8080"
	newURL := &url.URL{Host: "zk:2181", Path: "/services"}
	tests := map[string]struct {
		setup func(*fakeZkClient)
		call  func(*ZkAdapter, *fakeZkClient) error
		want  string
	}{
		"connect": {nil, func(*ZkAdapter, *fakeZkClient) error {
			f := &Factory{connect: func([]string, time.Duration) (zkClient, error) { return nil, boom }}
			_, err := f.New(newURL)
			return err
		}, "zookeeper: connect: boom"},
		"create base path": {func(c *fakeZkClient) { c.createErr["/services"] = boom }, func(_ *ZkAdapter, c *fakeZkClient) error {
			_, err := fakeFactory(c).New(newURL)
			return err
		}, "zookeeper: create base path \"/services\": boom"},
		"ping":                {func(c *fakeZkClient) { c.existErr["/"] = boom }, ping, "zookeeper: ping: boom"},
		"check service path":  {func(c *fakeZkClient) { c.existErr[base] = boom }, register(svc), "zookeeper: check service path " + strconv.Quote(base) + ": boom"},
		"create service path": {func(c *fakeZkClient) { c.createErr[base] = boom }, register(svc), "zookeeper: create service path " + strconv.Quote(base) + ": boom"},
		"check node":          {func(c *fakeZkClient) { c.existErr[node] = boom }, register(svc), "zookeeper: check node " + strconv.Quote(node) + ": boom"},
		"create node":         {func(c *fakeZkClient) { c.createErr[node] = boom }, register(svc), "zookeeper: create node " + strconv.Quote(node) + ": boom"},
		"update node": {func(c *fakeZkClient) {
			c.exists[base], c.exists[node] = true, true
			c.setErr[node] = boom
		}, register(svc), "zookeeper: update node " + strconv.Quote(node) + ": boom"},
		"delete node":         {func(c *fakeZkClient) { c.deleteErr[node] = boom }, deregister(svc), "zookeeper: delete node " + strconv.Quote(node) + ": boom"},
		"list nodes":          {func(c *fakeZkClient) { c.childErr[base] = boom }, deregister(svc), "zookeeper: list nodes " + strconv.Quote(base) + ": boom"},
		"delete service path": {func(c *fakeZkClient) { c.deleteErr[base] = boom }, deregister(svc), "zookeeper: delete service path " + strconv.Quote(base) + ": boom"},
		"list services":       {func(c *fakeZkClient) { c.childErr["/services"] = boom }, services, "zookeeper: list services \"/services\": boom"},
		"list service nodes": {func(c *fakeZkClient) {
			c.children["/services"] = []string{"web"}
			c.childErr[base] = boom
		}, services, "zookeeper: list nodes " + strconv.Quote(base) + ": boom"},
		"read node": {func(c *fakeZkClient) {
			c.children["/services"] = []string{"web"}
			c.children[base] = []string{"10.0.0.1:8080"}
			c.getErr[node] = boom
		}, services, "zookeeper: read node " + strconv.Quote(node) + ": boom"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := newFakeClient()
			if tt.setup != nil {
				tt.setup(c)
			}
			err := tt.call(&ZkAdapter{client: c, path: "/services"}, c)
			require.ErrorIs(t, err, boom)
			assert.EqualError(t, err, tt.want)
		})
	}
}

func ping(a *ZkAdapter, _ *fakeZkClient) error { return a.Ping() }

func register(svc *bridge.Service) func(*ZkAdapter, *fakeZkClient) error {
	return func(a *ZkAdapter, _ *fakeZkClient) error { return a.Register(svc) }
}

func deregister(svc *bridge.Service) func(*ZkAdapter, *fakeZkClient) error {
	return func(a *ZkAdapter, _ *fakeZkClient) error { return a.Deregister(svc) }
}

func services(a *ZkAdapter, _ *fakeZkClient) error {
	_, err := a.Services()
	return err
}

func TestErrorsQuoteServicePaths(t *testing.T) {
	c := newFakeClient()
	c.existErr["/services/web\nforged"] = errors.New("boom")
	svc := &bridge.Service{Name: "web\nforged", ID: "web-1", IP: "10.0.0.1", Port: 8080}

	err := (&ZkAdapter{client: c, path: "/services"}).Register(svc)

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "\n", "a control character in the service name must not reach the log line")
	assert.EqualError(t, err, `zookeeper: check service path "/services/web\nforged": boom`)
}
