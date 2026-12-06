package zookeeper

import (
	"encoding/json"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/fayrus/registrator/internal/bridge"
	"github.com/samuel/go-zookeeper/zk"
)

type fakeZkClient struct {
	exists    map[string]bool
	existErr  map[string]error
	createErr map[string]error
	setErr    map[string]error
	deleteErr map[string]error
	children  map[string][]string
	childErr  map[string]error
	data      map[string][]byte
	getErr    map[string]error
	closed    int
}

func newFakeClient() *fakeZkClient {
	return &fakeZkClient{
		exists:    make(map[string]bool),
		existErr:  make(map[string]error),
		createErr: make(map[string]error),
		setErr:    make(map[string]error),
		deleteErr: make(map[string]error),
		children:  make(map[string][]string),
		childErr:  make(map[string]error),
		data:      make(map[string][]byte),
		getErr:    make(map[string]error),
	}
}

func (f *fakeZkClient) Exists(path string) (bool, *zk.Stat, error) {
	return f.exists[path], nil, f.existErr[path]
}

func (f *fakeZkClient) Create(path string, data []byte, flags int32, acl []zk.ACL) (string, error) {
	if err := f.createErr[path]; err != nil {
		return "", err
	}
	f.exists[path] = true
	f.data[path] = data
	return path, nil
}

func (f *fakeZkClient) Set(path string, data []byte, version int32) (*zk.Stat, error) {
	if err := f.setErr[path]; err != nil {
		return nil, err
	}
	f.data[path] = data
	return nil, nil
}

func (f *fakeZkClient) Delete(path string, version int32) error {
	if err := f.deleteErr[path]; err != nil {
		return err
	}
	delete(f.exists, path)
	return nil
}

func (f *fakeZkClient) Children(path string) ([]string, *zk.Stat, error) {
	return f.children[path], nil, f.childErr[path]
}

func (f *fakeZkClient) Get(path string) ([]byte, *zk.Stat, error) {
	return f.data[path], nil, f.getErr[path]
}

func (f *fakeZkClient) Close() {
	f.closed++
}

// useFakeConnect makes Factory.New use c instead of dialing ZooKeeper.
func useFakeConnect(t *testing.T, c *fakeZkClient) {
	t.Helper()
	orig := zkConnect
	zkConnect = func([]string, time.Duration) (zkClient, error) { return c, nil }
	t.Cleanup(func() { zkConnect = orig })
}

func TestNew_ReturnsConnectError(t *testing.T) {
	orig := zkConnect
	zkConnect = func([]string, time.Duration) (zkClient, error) { return nil, errors.New("zk: bad server") }
	t.Cleanup(func() { zkConnect = orig })

	if _, err := new(Factory).New(&url.URL{Host: "zk:2181", Path: "/services"}); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestZkConnect_ReturnsClient(t *testing.T) {
	// zk.Connect dials in the background, so no server is needed.
	c, err := zkConnect([]string{"127.0.0.1:1"}, time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	c.Close()
}

func TestZkConnect_ReturnsDialError(t *testing.T) {
	c, err := zkConnect([]string{"bad:host:port"}, time.Second)
	if err == nil {
		c.Close()
		t.Fatal("expected error, got nil")
	}
	if c != nil {
		t.Fatalf("client = %v, want nil", c)
	}
}

func TestNew_ClosesConnectionWhenExistsFails(t *testing.T) {
	c := newFakeClient()
	c.existErr["/services"] = errors.New("zk: connection closed")
	useFakeConnect(t, c)

	if _, err := new(Factory).New(&url.URL{Host: "zk:2181", Path: "/services"}); err == nil {
		t.Fatal("expected error, got nil")
	}
	if c.closed != 1 {
		t.Fatalf("connection closed %d times, want 1", c.closed)
	}
}

func TestNew_ClosesConnectionWhenCreateFails(t *testing.T) {
	c := newFakeClient()
	c.createErr["/services"] = errors.New("zk: not authenticated")
	useFakeConnect(t, c)

	if _, err := new(Factory).New(&url.URL{Host: "zk:2181", Path: "/services"}); err == nil {
		t.Fatal("expected error, got nil")
	}
	if c.closed != 1 {
		t.Fatalf("connection closed %d times, want 1", c.closed)
	}
}

func TestNew_KeepsConnectionOpenOnSuccess(t *testing.T) {
	c := newFakeClient()
	useFakeConnect(t, c)

	a, err := new(Factory).New(&url.URL{Host: "zk:2181", Path: "/services"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.closed != 0 {
		t.Fatalf("connection closed %d times, want 0", c.closed)
	}
	if err := a.(*ZkAdapter).Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if c.closed != 1 {
		t.Fatalf("connection closed %d times after Close, want 1", c.closed)
	}
}

func testService() *bridge.Service {
	return &bridge.Service{
		ID:   "host:web:8080",
		Name: "web",
		IP:   "10.0.0.1",
		Port: 8080,
		Origin: bridge.ServicePort{
			ExposedPort: "8080",
			ContainerID: "abc123",
		},
	}
}

func adapter(client zkClient) *ZkAdapter {
	return &ZkAdapter{client: client, path: "/services"}
}

func TestRegister_CreatesBasePathAndServiceNode(t *testing.T) {
	c := newFakeClient()
	svc := testService()

	if err := adapter(c).Register(svc); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !c.exists["/services/web"] {
		t.Error("base path not created")
	}
	if !c.exists["/services/web/10.0.0.1:8080"] {
		t.Error("service node not created")
	}
	var body ZnodeBody
	if err := json.Unmarshal(c.data["/services/web/10.0.0.1:8080"], &body); err != nil {
		t.Fatalf("unexpected payload error: %v", err)
	}
	if body.ID != "host:web:8080" {
		t.Errorf("unexpected service ID in payload: %s", body.ID)
	}
}

func TestRegister_SkipsBasePathCreationIfExists(t *testing.T) {
	c := newFakeClient()
	c.exists["/services/web"] = true
	c.createErr["/services/web"] = errors.New("should not be called")

	if err := adapter(c).Register(testService()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRegister_ReturnsErrorOnExistsFail(t *testing.T) {
	c := newFakeClient()
	c.existErr["/services/web"] = errors.New("zk: connection closed")

	if err := adapter(c).Register(testService()); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestRegister_ReturnsErrorOnBasePathCreateFail(t *testing.T) {
	c := newFakeClient()
	c.createErr["/services/web"] = errors.New("zk: node exists")

	if err := adapter(c).Register(testService()); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestRegister_ReturnsErrorOnServiceNodeCreateFail(t *testing.T) {
	c := newFakeClient()
	c.createErr["/services/web/10.0.0.1:8080"] = errors.New("zk: node exists")

	if err := adapter(c).Register(testService()); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestRegister_UpdatesExistingServiceNode(t *testing.T) {
	c := newFakeClient()
	c.exists["/services/web"] = true
	c.exists["/services/web/10.0.0.1:8080"] = true
	c.createErr["/services/web/10.0.0.1:8080"] = errors.New("should not be called")

	if err := adapter(c).Register(testService()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var body ZnodeBody
	if err := json.Unmarshal(c.data["/services/web/10.0.0.1:8080"], &body); err != nil {
		t.Fatalf("unexpected payload error: %v", err)
	}
	if body.ID != "host:web:8080" {
		t.Errorf("unexpected service ID in payload: %s", body.ID)
	}
}

func TestRegister_ReturnsErrorOnServiceNodeExistsFail(t *testing.T) {
	c := newFakeClient()
	c.exists["/services/web"] = true
	c.existErr["/services/web/10.0.0.1:8080"] = errors.New("zk: connection closed")

	if err := adapter(c).Register(testService()); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestRegister_ReturnsErrorOnServiceNodeSetFail(t *testing.T) {
	c := newFakeClient()
	c.exists["/services/web"] = true
	c.exists["/services/web/10.0.0.1:8080"] = true
	c.setErr["/services/web/10.0.0.1:8080"] = errors.New("zk: connection closed")

	if err := adapter(c).Register(testService()); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestRefresh_UpdatesExistingServiceNodeWithoutError(t *testing.T) {
	c := newFakeClient()
	c.exists["/services/web"] = true
	c.exists["/services/web/10.0.0.1:8080"] = true
	c.createErr["/services/web/10.0.0.1:8080"] = errors.New("should not be called")

	if err := adapter(c).Refresh(testService()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDeregister_DeletesServiceNodeAndBasePath(t *testing.T) {
	c := newFakeClient()
	c.exists["/services/web"] = true
	c.exists["/services/web/10.0.0.1:8080"] = true
	c.children["/services/web"] = []string{}

	if err := adapter(c).Deregister(testService()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.exists["/services/web"] {
		t.Error("base path should have been deleted")
	}
}

func TestDeregister_KeepsBasePathIfOtherChildrenExist(t *testing.T) {
	c := newFakeClient()
	c.exists["/services/web"] = true
	c.exists["/services/web/10.0.0.1:8080"] = true
	c.children["/services/web"] = []string{"10.0.0.2:8080"}

	if err := adapter(c).Deregister(testService()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !c.exists["/services/web"] {
		t.Error("base path should have been kept")
	}
}

func TestDeregister_ReturnsErrorIfDeleteFails(t *testing.T) {
	c := newFakeClient()
	c.deleteErr["/services/web/10.0.0.1:8080"] = errors.New("zk: no node")

	if err := adapter(c).Deregister(testService()); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestPing_Success(t *testing.T) {
	c := newFakeClient()
	c.exists["/"] = true

	if err := adapter(c).Ping(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPing_ReturnsErrorOnFail(t *testing.T) {
	c := newFakeClient()
	c.existErr["/"] = errors.New("zk: connection closed")

	if err := adapter(c).Ping(); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestServices_ListsRegisteredServices(t *testing.T) {
	c := newFakeClient()
	c.children["/services"] = []string{"web", "api"}
	c.children["/services/web"] = []string{"10.0.0.1:8080"}
	c.children["/services/api"] = []string{"10.0.0.2:9000"}
	c.data["/services/web/10.0.0.1:8080"] = []byte(`{"ID":"host:web:8080","Name":"web","IP":"10.0.0.1","PublicPort":8080,"Tags":["blue"],"Attrs":{"version":"1"}}`)
	c.data["/services/api/10.0.0.2:9000"] = []byte(`{"ID":"host:api:9000","Name":"api","IP":"10.0.0.2","PublicPort":9000}`)

	svcs, err := adapter(c).Services()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(svcs) != 2 {
		t.Fatalf("expected 2 services, got %d", len(svcs))
	}
	if svcs[0].ID != "host:web:8080" || svcs[0].Name != "web" || svcs[0].IP != "10.0.0.1" || svcs[0].Port != 8080 {
		t.Errorf("unexpected first service: %+v", svcs[0])
	}
	if len(svcs[0].Tags) != 1 || svcs[0].Tags[0] != "blue" {
		t.Errorf("unexpected tags: %+v", svcs[0].Tags)
	}
	if svcs[0].Attrs["version"] != "1" {
		t.Errorf("unexpected attrs: %+v", svcs[0].Attrs)
	}
	if svcs[1].ID != "host:api:9000" || svcs[1].Name != "api" || svcs[1].IP != "10.0.0.2" || svcs[1].Port != 9000 {
		t.Errorf("unexpected second service: %+v", svcs[1])
	}
}

func TestServices_SkipsLegacyAndMalformedNodes(t *testing.T) {
	c := newFakeClient()
	c.children["/services"] = []string{"web"}
	c.children["/services/web"] = []string{"10.0.0.1:8080", "10.0.0.2:8080", "10.0.0.3:8080"}
	c.data["/services/web/10.0.0.1:8080"] = []byte(`{"ID":"host:web:8080","Name":"web","IP":"10.0.0.1","PublicPort":8080}`)
	c.data["/services/web/10.0.0.2:8080"] = []byte(`{"Name":"web","IP":"10.0.0.2","PublicPort":8080}`)
	c.data["/services/web/10.0.0.3:8080"] = []byte(`not-json`)

	svcs, err := adapter(c).Services()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(svcs) != 1 {
		t.Fatalf("expected 1 service, got %d", len(svcs))
	}
	if svcs[0].ID != "host:web:8080" {
		t.Errorf("unexpected service: %+v", svcs[0])
	}
}

func TestServices_ReturnsErrorOnBaseChildrenFail(t *testing.T) {
	c := newFakeClient()
	c.childErr["/services"] = errors.New("zk: connection closed")

	if _, err := adapter(c).Services(); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestServices_ReturnsErrorOnServiceChildrenFail(t *testing.T) {
	c := newFakeClient()
	c.children["/services"] = []string{"web"}
	c.childErr["/services/web"] = errors.New("zk: connection closed")

	if _, err := adapter(c).Services(); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestServices_ReturnsErrorOnGetFail(t *testing.T) {
	c := newFakeClient()
	c.children["/services"] = []string{"web"}
	c.children["/services/web"] = []string{"10.0.0.1:8080"}
	c.getErr["/services/web/10.0.0.1:8080"] = errors.New("zk: connection closed")

	if _, err := adapter(c).Services(); err == nil {
		t.Fatal("expected error, got nil")
	}
}
