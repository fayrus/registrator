package bridge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	dockerapi "github.com/fsouza/go-dockerclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewError(t *testing.T) {
	bridge, err := New(nil, "", Config{})
	assert.Nil(t, bridge)
	assert.Error(t, err)
}

func TestNewValid(t *testing.T) {
	Register(new(fakeFactory), "fake")
	// Note: the following is valid for New() since it does not
	// actually connect to docker.
	bridge, err := New(nil, "fake://", Config{})

	assert.NotNil(t, bridge)
	assert.NoError(t, err)
}

func newTestBridge(config Config) *Bridge {
	return &Bridge{
		config:         config,
		registry:       &fakeAdapter{},
		services:       make(map[string][]*Service),
		deadContainers: make(map[string]*DeadContainer),
	}
}

func minimalContainer(hostIP, containerIP string) *dockerapi.Container {
	return &dockerapi.Container{
		ID:   "abcdef1234567890",
		Name: "/test-container",
		Config: &dockerapi.Config{
			Image: "test-image",
			Env:   []string{"SERVICE_NAME=test-svc"},
		},
		HostConfig: &dockerapi.HostConfig{
			NetworkMode: "bridge",
		},
		NetworkSettings: &dockerapi.NetworkSettings{
			IPAddress: containerIP,
			Ports:     map[dockerapi.Port][]dockerapi.PortBinding{},
		},
	}
}

func TestIpFromContainer_UsesContainerIP(t *testing.T) {
	b := newTestBridge(Config{IpFromContainer: true})
	port := ServicePort{
		HostIP:      "192.168.1.10",
		HostPort:    "32000",
		ExposedIP:   "172.17.0.5",
		ExposedPort: "8080",
		PortType:    "tcp",
		ContainerID: "abcdef1234567890",
		container:   minimalContainer("192.168.1.10", "172.17.0.5"),
	}
	svc, err := b.newService(port, false)
	assert.NoError(t, err)
	assert.NotNil(t, svc)
	assert.Equal(t, "172.17.0.5", svc.IP)
}

func TestExecuteTagTemplate_Static(t *testing.T) {
	result, err := executeTagTemplate("web,api", minimalContainer("", ""))
	assert.NoError(t, err)
	assert.Equal(t, "web,api", result)
}

func TestExecuteTagTemplate_WithContainerField(t *testing.T) {
	c := minimalContainer("", "")
	c.Config.Hostname = "myhost"
	result, err := executeTagTemplate("host-{{.Config.Hostname}}", c)
	assert.NoError(t, err)
	assert.Equal(t, "host-myhost", result)
}

func TestExecuteTagTemplate_InvalidTemplate(t *testing.T) {
	_, err := executeTagTemplate("host-{{.Config.Hostname", minimalContainer("", ""))
	assert.Error(t, err)
}

func TestIpFromContainer_Disabled_UsesHostIP(t *testing.T) {
	b := newTestBridge(Config{IpFromContainer: false})
	port := ServicePort{
		HostIP:      "192.168.1.10",
		HostPort:    "32000",
		ExposedIP:   "172.17.0.5",
		ExposedPort: "8080",
		PortType:    "tcp",
		ContainerID: "abcdef1234567890",
		container:   minimalContainer("192.168.1.10", "172.17.0.5"),
	}
	svc, err := b.newService(port, false)
	assert.NoError(t, err)
	assert.NotNil(t, svc)
	assert.Equal(t, "192.168.1.10", svc.IP)
}

func TestNewService_InvalidPortTagsOnlyFailAffectedService(t *testing.T) {
	b := newTestBridge(Config{})
	container := minimalContainer("192.168.1.10", "172.17.0.5")
	container.Config.Env = []string{
		"SERVICE_NAME=test-svc",
		"SERVICE_8080_TAGS=broken-{{.Config.Hostname",
		"SERVICE_9090_TAGS=ok",
	}

	invalidPort := ServicePort{
		HostIP:      "192.168.1.10",
		HostPort:    "32000",
		ExposedIP:   "172.17.0.5",
		ExposedPort: "8080",
		PortType:    "tcp",
		ContainerID: "abcdef1234567890",
		container:   container,
	}
	validPort := ServicePort{
		HostIP:      "192.168.1.10",
		HostPort:    "32001",
		ExposedIP:   "172.17.0.5",
		ExposedPort: "9090",
		PortType:    "tcp",
		ContainerID: "abcdef1234567890",
		container:   container,
	}

	invalidService, invalidErr := b.newService(invalidPort, true)
	validService, validErr := b.newService(validPort, true)

	assert.Nil(t, invalidService)
	assert.Error(t, invalidErr)
	assert.NoError(t, validErr)
	assert.NotNil(t, validService)
	assert.Equal(t, []string{"ok"}, validService.Tags)
}

func TestNewService_TrimServiceTags(t *testing.T) {
	container := minimalContainer("192.168.1.10", "172.17.0.5")
	container.Config.Hostname = " api "
	container.Config.Labels = map[string]string{
		"SERVICE_TAGS": ` web , {{.Config.Hostname}}, key=value\, more `,
	}
	port := ServicePort{
		HostIP:      "192.168.1.10",
		ExposedPort: "8080",
		PortType:    "udp",
		container:   container,
	}

	for _, tt := range []struct {
		name string
		trim bool
		want []string
	}{
		{"disabled", false, []string{" web ", "  api ", " key=value, more ", " global ", "udp"}},
		{"enabled", true, []string{"web", "api", "key=value, more", " global ", "udp"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBridge(Config{ForceTags: " global ", TrimServiceTags: tt.trim})
			service, err := b.newService(port, false)
			if assert.NoError(t, err) {
				assert.Equal(t, tt.want, service.Tags)
			}
		})
	}
}

func TestNewService_ShortNetworkContainerReference(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/db/json") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Id":"db","NetworkSettings":{"IPAddress":"172.17.0.9"}}`))
	}))
	defer srv.Close()

	docker, err := dockerapi.NewClient(srv.URL)
	assert.NoError(t, err)

	b := newTestBridge(Config{})
	b.docker = docker
	container := minimalContainer("192.168.1.10", "")
	container.HostConfig.NetworkMode = "container:db"
	port := ServicePort{
		HostIP:      "192.168.1.10",
		HostPort:    "32000",
		ExposedPort: "8080",
		PortType:    "tcp",
		ContainerID: "abcdef1234567890",
		container:   container,
	}

	svc, err := b.newService(port, false)
	assert.NoError(t, err)
	assert.NotNil(t, svc)
	assert.Equal(t, "172.17.0.9", svc.IP)
}

type closingAdapter struct {
	recordingAdapter
	closed   int
	closeErr error
}

func (a *closingAdapter) Close() error {
	a.closed++
	return a.closeErr
}

func TestBridgeClose_ClosesAdapterThatHoldsAClient(t *testing.T) {
	adapter := &closingAdapter{closeErr: errors.New("close failed")}
	b := &Bridge{registry: adapter}

	assert.EqualError(t, b.Close(), "close failed")
	assert.Equal(t, 1, adapter.closed)
}

func TestBridgeClose_SkipsAdapterWithoutClose(t *testing.T) {
	b := &Bridge{registry: &recordingAdapter{}}

	assert.NoError(t, b.Close())
}

func TestTmplHTTPGet(t *testing.T) {
	big := strings.Repeat("x", maxHTTPGetBody+10)
	tests := map[string]struct {
		status int
		body   string
		want   string
	}{
		"success":        {status: http.StatusOK, body: "a,b", want: "a,b"},
		"server error":   {status: http.StatusInternalServerError, body: "<html>error</html>", want: ""},
		"not found":      {status: http.StatusNotFound, body: "missing", want: ""},
		"oversized body": {status: http.StatusOK, body: big, want: ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			assert.Equal(t, tt.want, string(tmplHTTPGet(srv.URL)))
		})
	}
}

func TestNewService_UserDefinedNetwork(t *testing.T) {
	tests := map[string]struct {
		internal bool
		wantIP   string
		wantPort int
	}{
		"published port uses the host binding": {wantIP: "192.168.1.10", wantPort: 8080},
		"-internal uses the container address": {internal: true, wantIP: "172.20.0.5", wantPort: 80},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			b := newTestBridge(Config{Internal: tt.internal})
			container := minimalContainer("", "")
			container.HostConfig.NetworkMode = "app"
			container.NetworkSettings.Networks = map[string]dockerapi.ContainerNetwork{"app": {IPAddress: "172.20.0.5"}}
			port := servicePort(container, "80/tcp", []dockerapi.PortBinding{{HostIP: "192.168.1.10", HostPort: "8080"}})

			service, err := b.newService(port, false)

			require.NoError(t, err)
			assert.Equal(t, tt.wantIP, service.IP)
			assert.Equal(t, tt.wantPort, service.Port)
		})
	}
}
