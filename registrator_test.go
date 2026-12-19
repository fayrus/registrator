package main

import (
	"context"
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

type fakeEventSource struct {
	mu        sync.Mutex
	pingFails int
	pings     int
	added     chan chan<- *dockerapi.APIEvents
	removed   []chan *dockerapi.APIEvents
}

func newFakeEventSource() *fakeEventSource {
	return &fakeEventSource{added: make(chan chan<- *dockerapi.APIEvents, 10)}
}

func (f *fakeEventSource) AddEventListener(listener chan<- *dockerapi.APIEvents) error {
	f.added <- listener
	return nil
}

func (f *fakeEventSource) RemoveEventListener(listener chan *dockerapi.APIEvents) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, listener)
	return nil
}

func (f *fakeEventSource) PingWithContext(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pings++
	if f.pingFails != 0 {
		f.pingFails--
		return errors.New("docker unreachable")
	}
	return nil
}

func (f *fakeEventSource) pingCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pings
}

func (f *fakeEventSource) removedListeners() []chan *dockerapi.APIEvents {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]chan *dockerapi.APIEvents(nil), f.removed...)
}

type recordingHandler struct {
	mu             sync.Mutex
	calls          []string
	reconciles     int
	reconcileFails int           // negative fails forever
	release        chan struct{} // when set, Add blocks until it is closed
}

func (h *recordingHandler) record(call string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, call)
}

func (h *recordingHandler) Add(id string) {
	if h.release != nil {
		<-h.release
	}
	h.record("add " + id)
}

func (h *recordingHandler) RemoveOnExit(id string) { h.record("remove " + id) }

func (h *recordingHandler) Reconcile() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reconciles++
	if h.reconcileFails != 0 {
		h.reconcileFails--
		return errors.New("list failed")
	}
	return nil
}

func (h *recordingHandler) snapshot() ([]string, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.calls...), h.reconciles
}

func newTestWatcher(docker eventSource, b eventHandler) *eventWatcher {
	return &eventWatcher{docker: docker, bridge: b, delay: func(int) time.Duration { return time.Millisecond }}
}

func runWatcher(ctx context.Context, w *eventWatcher, events chan *dockerapi.APIEvents) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		w.run(ctx, events)
		close(done)
	}()
	return done
}

func TestEventWatcher_DispatchesUntilCanceled(t *testing.T) {
	source, handler := newFakeEventSource(), &recordingHandler{}
	w := newTestWatcher(source, handler)
	ctx, cancel := context.WithCancel(context.Background())
	events := newEventsChannel()
	done := runWatcher(ctx, w, events)

	events <- &dockerapi.APIEvents{Status: "start", ID: "c1"}
	events <- &dockerapi.APIEvents{Status: "die", ID: "c2"}
	events <- &dockerapi.APIEvents{Status: "create", ID: "c3"}
	testassert.Eventually(t, func() bool { calls, _ := handler.snapshot(); return len(calls) == 2 }, time.Second, time.Millisecond)

	cancel()
	<-done
	w.wait()

	calls, reconciles := handler.snapshot()
	testassert.ElementsMatch(t, []string{"add c1", "remove c2"}, calls)
	testassert.Zero(t, reconciles)
	testassert.Equal(t, []chan *dockerapi.APIEvents{events}, source.removedListeners(), "the listener is removed on shutdown")
}

func TestEventWatcher_ReconnectsWhenStreamCloses(t *testing.T) {
	source, handler := newFakeEventSource(), &recordingHandler{reconcileFails: 1}
	source.pingFails = 2
	w := newTestWatcher(source, handler)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := newEventsChannel()
	done := runWatcher(ctx, w, events)

	close(events) // what go-dockerclient does when the stream ends

	var reconnected chan<- *dockerapi.APIEvents
	select {
	case reconnected = <-source.added:
	case <-time.After(time.Second):
		t.Fatal("no new listener after the stream closed")
	}
	reconnected <- &dockerapi.APIEvents{Status: "start", ID: "c1"}

	testassert.Eventually(t, func() bool { calls, _ := handler.snapshot(); return len(calls) == 1 }, time.Second, time.Millisecond, "events flow again once the resync succeeds")
	_, reconciles := handler.snapshot()
	testassert.Equal(t, 2, reconciles, "a failed resync is retried")
	testassert.Equal(t, 3, source.pingCount(), "ping is retried until Docker answers")

	cancel()
	<-done
}

func TestEventWatcher_StopsWhileReconnecting(t *testing.T) {
	source, handler := newFakeEventSource(), &recordingHandler{}
	source.pingFails = -1 // never answers
	w := newTestWatcher(source, handler)
	ctx, cancel := context.WithCancel(context.Background())
	events := newEventsChannel()
	done := runWatcher(ctx, w, events)

	close(events)
	testassert.Eventually(t, func() bool { return source.pingCount() > 0 }, time.Second, time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watcher kept reconnecting after shutdown")
	}
	_, reconciles := handler.snapshot()
	testassert.Zero(t, reconciles)
	testassert.Empty(t, source.added)
}

func TestEventWatcher_StopsWhileResyncKeepsFailing(t *testing.T) {
	source, handler := newFakeEventSource(), &recordingHandler{reconcileFails: -1}
	w := newTestWatcher(source, handler)
	ctx, cancel := context.WithCancel(context.Background())
	events := newEventsChannel()
	done := runWatcher(ctx, w, events)

	close(events)
	reconnected := <-source.added
	testassert.Eventually(t, func() bool { _, n := handler.snapshot(); return n > 1 }, time.Second, time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watcher kept resyncing after shutdown")
	}
	removed := source.removedListeners()
	require.Len(t, removed, 1)
	testassert.Equal(t, reconnected, chan<- *dockerapi.APIEvents(removed[0]), "the new listener is removed on shutdown")
}

func TestEventWatcher_WaitsForInFlightHandlers(t *testing.T) {
	source, handler := newFakeEventSource(), &recordingHandler{release: make(chan struct{})}
	w := newTestWatcher(source, handler)
	ctx, cancel := context.WithCancel(context.Background())
	events := newEventsChannel()
	done := runWatcher(ctx, w, events)

	events <- &dockerapi.APIEvents{Status: "start", ID: "c1"}
	time.Sleep(10 * time.Millisecond) // let the loop dispatch the event
	cancel()
	<-done

	waited := make(chan struct{})
	go func() { w.wait(); close(waited) }()
	select {
	case <-waited:
		t.Fatal("shutdown did not wait for the in-flight handler")
	case <-time.After(20 * time.Millisecond):
	}
	close(handler.release)
	<-waited
	calls, _ := handler.snapshot()
	testassert.Equal(t, []string{"add c1"}, calls)
}

func TestReconnectDelay(t *testing.T) {
	tests := map[int]time.Duration{0: time.Second, 1: 2 * time.Second, 4: 16 * time.Second, 5: 30 * time.Second, 100: 30 * time.Second}
	for attempt, want := range tests {
		testassert.Equal(t, want, reconnectDelay(attempt), "attempt %d", attempt)
	}
}

func TestTicker_StopWaitsForRunningTick(t *testing.T) {
	var wg sync.WaitGroup
	quit := make(chan struct{})
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	startTicker(time.Millisecond, func() {
		once.Do(func() { close(started) })
		<-release
	}, quit, &wg)

	<-started
	close(quit)
	waited := make(chan struct{})
	go func() { wg.Wait(); close(waited) }()
	select {
	case <-waited:
		t.Fatal("stop did not wait for the running tick")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	<-waited
}
