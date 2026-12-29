package consul

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	consulapi "github.com/hashicorp/consul/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestErrorsNameBackendAndAction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse("consul://" + srv.Listener.Addr().String())
	require.NoError(t, err)
	a, err := new(Factory).New(u)
	require.NoError(t, err)

	tests := map[string]struct {
		call   func() error
		prefix string
	}{
		"ping":       {a.Ping, "consul: ping: "},
		"register":   {func() error { return a.Register(newTestService(nil)) }, "consul: register service: "},
		"deregister": {func() error { return a.Deregister(newTestService(nil)) }, "consul: deregister service: "},
		"services": {func() error {
			_, err := a.Services()
			return err
		}, "consul: list services: "},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			err := tt.call()
			var statusErr consulapi.StatusError
			require.ErrorAs(t, err, &statusErr)
			assert.Equal(t, http.StatusInternalServerError, statusErr.Code)
			assert.True(t, strings.HasPrefix(err.Error(), tt.prefix), "error %q lacks prefix %q", err, tt.prefix)
		})
	}
}
