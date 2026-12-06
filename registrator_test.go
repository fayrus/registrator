package main

import (
	"errors"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/fayrus/registrator/internal/bridge"
	dockerapi "github.com/fsouza/go-dockerclient"
	testassert "github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type flakyFactory struct {
	mu               sync.Mutex
	constructorFails int
	pingFails        int
	newCalls         int
	pingCalls        int
	closeCalls       int
	closeErr         error
}

func (f *flakyFactory) New(uri *url.URL) (bridge.RegistryAdapter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.newCalls++
	if f.constructorFails > 0 {
		f.constructorFails--
		return nil, errors.New("transient constructor failure")
	}

	return &flakyAdapter{factory: f}, nil
}

type flakyAdapter struct {
	factory *flakyFactory
}

func (a *flakyAdapter) Ping() error {
	a.factory.mu.Lock()
	defer a.factory.mu.Unlock()

	a.factory.pingCalls++
	if a.factory.pingFails > 0 {
		a.factory.pingFails--
		return errors.New("transient ping failure")
	}

	return nil
}

func (a *flakyAdapter) Close() error {
	a.factory.mu.Lock()
	defer a.factory.mu.Unlock()

	a.factory.closeCalls++
	return a.factory.closeErr
}

func (a *flakyAdapter) Register(service *bridge.Service) error {
	return nil
}

func (a *flakyAdapter) Deregister(service *bridge.Service) error {
	return nil
}

func (a *flakyAdapter) Refresh(service *bridge.Service) error {
	return nil
}

func (a *flakyAdapter) Services() ([]*bridge.Service, error) {
	return nil, nil
}

func TestConnectWithRetryRetriesConstructorFailures(t *testing.T) {
	factory := &flakyFactory{constructorFails: 2}
	registered := bridge.AdapterFactories.Register(factory, "flaky-constructor")
	require.True(t, registered)
	t.Cleanup(func() {
		bridge.AdapterFactories.Unregister("flaky-constructor")
	})

	b, err := connectWithRetry(nil, "flaky-constructor://", bridge.Config{}, 2, 0)
	require.NoError(t, err)
	require.NotNil(t, b)

	testassert.Equal(t, 3, factory.newCalls)
	testassert.Equal(t, 1, factory.pingCalls)
}

func TestConnectWithRetryRetriesPingFailures(t *testing.T) {
	factory := &flakyFactory{pingFails: 2}
	registered := bridge.AdapterFactories.Register(factory, "flaky-ping")
	require.True(t, registered)
	t.Cleanup(func() {
		bridge.AdapterFactories.Unregister("flaky-ping")
	})

	b, err := connectWithRetry(nil, "flaky-ping://", bridge.Config{}, 2, 0*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, b)

	testassert.Equal(t, 3, factory.newCalls)
	testassert.Equal(t, 3, factory.pingCalls)
	// The two adapters that failed Ping are closed; the returned one stays open.
	testassert.Equal(t, 2, factory.closeCalls)
}

func TestConnectWithRetryKeepsRetryingWhenCloseFails(t *testing.T) {
	factory := &flakyFactory{pingFails: 1, closeErr: errors.New("close failed")}
	registered := bridge.AdapterFactories.Register(factory, "flaky-close")
	require.True(t, registered)
	t.Cleanup(func() {
		bridge.AdapterFactories.Unregister("flaky-close")
	})

	b, err := connectWithRetry(nil, "flaky-close://", bridge.Config{}, 1, 0)
	require.NoError(t, err)
	require.NotNil(t, b)

	testassert.Equal(t, 2, factory.newCalls)
	testassert.Equal(t, 1, factory.closeCalls)
}

// go-dockerclient hands each event to listeners with a non-blocking send
// (select with a default case) and drops it when the channel is not ready.
// A burst that arrives while the event loop is busy must not be lost.
func TestEventsChannel_KeepsBurstWhileLoopIsBusy(t *testing.T) {
	events := newEventsChannel()

	const burst = 500
	delivered := 0
	for i := 0; i < burst; i++ {
		select {
		case events <- &dockerapi.APIEvents{Status: "start"}:
			delivered++
		default: // what the library does when the listener is not ready
		}
	}

	testassert.Equal(t, burst, delivered, "events sent while nobody is receiving are dropped")
}

func TestValidateFlagsRejectsNegativeTtlValues(t *testing.T) {
	// validateFlags reads the flag values, so save and restore them.
	origTtl, origRefresh, origResync := *refreshTtl, *refreshInterval, *resyncInterval
	t.Cleanup(func() {
		*refreshTtl, *refreshInterval, *resyncInterval = origTtl, origRefresh, origResync
	})

	tests := []struct {
		name    string
		ttl     int
		refresh int
		resync  int
		wantErr bool
	}{
		{
			name:    "negative ttl",
			ttl:     -1,
			refresh: 0,
			resync:  0,
			wantErr: true,
		},
		{
			name:    "negative ttl-refresh",
			ttl:     0,
			refresh: -1,
			resync:  0,
			wantErr: true,
		},
		{
			name:    "negative resync",
			ttl:     0,
			refresh: 0,
			resync:  -1,
			wantErr: true,
		},
		{
			name:    "zero values pass",
			ttl:     0,
			refresh: 0,
			resync:  0,
			wantErr: false,
		},
		{
			name:    "valid ttl pair passes",
			ttl:     30,
			refresh: 10,
			resync:  60,
			wantErr: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			*refreshTtl, *refreshInterval, *resyncInterval = tc.ttl, tc.refresh, tc.resync
			err := validateFlags()
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
