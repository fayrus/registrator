package bridge

import (
	"strings"
	"sync"
	"testing"
	"time"

	dockerapi "github.com/fsouza/go-dockerclient"
	"github.com/stretchr/testify/assert"
)

// gatedAdapter runs gate before each registry call, so a test can hold a call.
type gatedAdapter struct {
	*recordingAdapter
	gate func(op, id string)
}

func (a *gatedAdapter) Register(s *Service) error {
	a.gate("register", s.ID)
	return a.recordingAdapter.Register(s)
}

func (a *gatedAdapter) Deregister(s *Service) error {
	a.gate("deregister", s.ID)
	return a.recordingAdapter.Deregister(s)
}

func (a *gatedAdapter) Refresh(s *Service) error {
	a.gate("refresh", s.ID)
	return a.recordingAdapter.Refresh(s)
}

// latch is closed once, by the test or by cleanup, to release held calls.
func latch(t *testing.T) (ch chan struct{}, release func()) {
	ch = make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(ch) }) }
	t.Cleanup(release)
	return ch, release
}

func finishes(fn func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	return done
}

func TestSlowRegistrationDoesNotBlockOtherContainers(t *testing.T) {
	b, docker, rec := newLifecycleBridge(t, Config{})
	docker.put(webContainer("c1", "slow", "80/tcp"))
	docker.put(webContainer("c2", "fast", "80/tcp"))
	held, release := latch(t)
	entered := make(chan struct{})
	var once sync.Once
	b.registry = &gatedAdapter{recordingAdapter: rec, gate: func(op, id string) {
		if op == "register" && strings.Contains(id, ":slow:") {
			once.Do(func() { close(entered) })
			<-held
		}
	}}

	slow := finishes(func() { b.Add("c1") })
	<-entered

	select {
	case <-finishes(func() { b.Add("c2") }):
	case <-time.After(2 * time.Second):
		t.Fatal("Add for another container waited for the held registration")
	}
	release()
	<-slow
	registered, _, _ := rec.snapshot()
	assert.ElementsMatch(t, []string{Hostname + ":slow:80", Hostname + ":fast:80"}, registered)
}

func TestSlowRetryDoesNotBlockOtherContainers(t *testing.T) {
	b, docker, rec := newLifecycleBridge(t, Config{})
	clock := useFakeClock(b)
	docker.put(webContainer("c1", "slow", "80/tcp"))
	docker.put(webContainer("c2", "fast", "80/tcp"))
	rec.setFailRegister(Hostname+":slow:80", true)
	b.Add("c1")
	rec.setFailRegister(Hostname+":slow:80", false)
	clock.advance(maxRetryDelay)

	held, release := latch(t)
	entered := make(chan struct{})
	var once sync.Once
	b.registry = &gatedAdapter{recordingAdapter: rec, gate: func(op, id string) {
		if op == "register" && strings.Contains(id, ":slow:") {
			once.Do(func() { close(entered) })
			<-held
		}
	}}
	retried := finishes(b.RetryPending)
	<-entered

	select {
	case <-finishes(func() { b.Add("c2") }):
	case <-time.After(2 * time.Second):
		t.Fatal("Add for another container waited for the held retry")
	}
	release()
	<-retried
}

func TestCleanupWaitsForARegistrationInProgress(t *testing.T) {
	b, docker, rec := newLifecycleBridge(t, Config{Cleanup: true})
	docker.put(webContainer("c1", "web", "80/tcp"))
	docker.set(func(f *fakeDocker) { f.nonExited = []string{"c1"} })
	serviceID := Hostname + ":web:80"
	rec.external = []*Service{{ID: serviceID, Name: "web"}} // left over from a previous run

	held, release := latch(t)
	entered := make(chan struct{})
	var once sync.Once
	b.registry = &gatedAdapter{recordingAdapter: rec, gate: func(op, id string) {
		if op == "register" {
			once.Do(func() { close(entered) })
			<-held
		}
	}}
	added := finishes(func() { b.Add("c1") })
	<-entered

	cleaned := finishes(func() { _ = b.cleanupStaleAndDangling() })
	time.Sleep(200 * time.Millisecond)
	release()
	<-added
	<-cleaned

	_, deregistered, _ := rec.snapshot()
	assert.NotContains(t, deregistered, serviceID, "cleanup must not remove a service that was being registered")
}

func TestCleanupDoesNotDeregisterAServiceBeingRemoved(t *testing.T) {
	b, docker, rec := newLifecycleBridge(t, Config{Cleanup: true, DeregisterCheck: "always"})
	c := webContainer("c1", "web", "80/tcp")
	docker.put(c)
	b.Add("c1")
	serviceID := Hostname + ":web:80"
	rec.external = []*Service{{ID: serviceID, Name: "web"}}
	docker.set(func(f *fakeDocker) {
		c.State = dockerapi.State{ExitCode: 0}
		f.nonExited = []string{"c1"}
	})

	held, release := latch(t)
	entered := make(chan struct{})
	var once sync.Once
	b.registry = &gatedAdapter{recordingAdapter: rec, gate: func(op, id string) {
		if op == "deregister" {
			once.Do(func() {
				close(entered)
				<-held
			})
		}
	}}
	removed := finishes(func() { b.RemoveOnExit("c1") })
	<-entered

	cleaned := finishes(func() { _ = b.cleanupStaleAndDangling() })
	time.Sleep(200 * time.Millisecond)
	release()
	<-removed
	<-cleaned

	_, deregistered, _ := rec.snapshot()
	assert.Equal(t, []string{serviceID}, deregistered, "the service is deregistered once, by the removal")
}

func TestRefreshSkipsServicesRemovedWhileItRuns(t *testing.T) {
	b, docker, rec := newLifecycleBridge(t, Config{DeregisterCheck: "always"})
	c1 := webContainer("c1", "one", "80/tcp")
	c2 := webContainer("c2", "two", "80/tcp")
	docker.put(c1)
	docker.put(c2)
	b.Add("c1")
	b.Add("c2")

	held, release := latch(t)
	first := make(chan string, 1)
	var once sync.Once
	b.registry = &gatedAdapter{recordingAdapter: rec, gate: func(op, id string) {
		if op == "refresh" {
			once.Do(func() {
				first <- id
				<-held
			})
		}
	}}

	refreshed := finishes(b.Refresh)
	other, otherID := c2, Hostname+":two:80"
	if <-first == otherID {
		other, otherID = c1, Hostname+":one:80"
	}
	docker.set(func(f *fakeDocker) { other.State = dockerapi.State{ExitCode: 0} })

	select {
	case <-finishes(func() { b.RemoveOnExit(other.ID) }):
	case <-time.After(2 * time.Second):
		t.Fatal("removing another container waited for the held refresh")
	}
	release()
	<-refreshed

	_, deregistered, refreshedIDs := rec.snapshot()
	assert.Contains(t, deregistered, otherID)
	assert.NotContains(t, refreshedIDs, otherID, "a service removed during the refresh is not refreshed again")
}

func TestRemoveOnExit_SameContainerAddWaits(t *testing.T) {
	b, docker, _ := newLifecycleBridge(t, Config{DeregisterCheck: "on-success"})
	c := webContainer("c1", "web", "80/tcp")
	docker.put(c)
	b.Add("c1")
	docker.set(func(f *fakeDocker) { c.State = dockerapi.State{ExitCode: 0} })

	addWaited := make(chan bool, 1)
	var once sync.Once
	docker.set(func(f *fakeDocker) {
		f.onInspect = func(id string) {
			once.Do(func() {
				added := finishes(func() { b.Add("c1") })
				select {
				case <-added:
					addWaited <- false
				case <-time.After(100 * time.Millisecond):
					addWaited <- true
				}
			})
		}
	})

	b.RemoveOnExit("c1")

	assert.True(t, <-addWaited, "an Add for the same container waits until the exit is handled")
}

func TestDockerCallsTimeOut(t *testing.T) {
	tests := []struct {
		name           string
		networkMode    string
		hang           func(f *fakeDocker, held <-chan struct{})
		call           func(b *Bridge)
		wantRegistered []string
	}{
		{
			name: "inspect on Add",
			hang: func(f *fakeDocker, held <-chan struct{}) { f.onInspect = func(string) { <-held } },
			call: func(b *Bridge) { b.Add("c1") },
		},
		{
			name: "list on Sync",
			hang: func(f *fakeDocker, held <-chan struct{}) { f.onList = func() { <-held } },
			call: func(b *Bridge) { _ = b.Sync(true) },
		},
		{
			name:        "inspect of the network container on Add",
			networkMode: "container:c0",
			hang: func(f *fakeDocker, held <-chan struct{}) {
				f.onInspect = func(id string) {
					if id == "c0" {
						<-held
					}
				}
			},
			call:           func(b *Bridge) { b.Add("c1") },
			wantRegistered: []string{Hostname + ":web:80"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, docker, rec := newLifecycleBridge(t, Config{})
			b.dockerTimeout = 50 * time.Millisecond
			c := webContainer("c1", "web", "80/tcp")
			if tt.networkMode != "" {
				c.HostConfig.NetworkMode = tt.networkMode
			}
			docker.put(c)
			held, _ := latch(t)
			docker.set(func(f *fakeDocker) { tt.hang(f, held) })

			select {
			case <-finishes(func() { tt.call(b) }):
			case <-time.After(2 * time.Second):
				t.Fatal("still waiting for Docker after 2s; no request timeout")
			}
			registered, _, _ := rec.snapshot()
			assert.Equal(t, tt.wantRegistered, registered)
		})
	}
}

func TestCleanupSkipsServicesDeregisteredAfterListing(t *testing.T) {
	tests := []struct {
		name             string
		deregisterBefore bool // deregistered before cleanup read the registry
		wantDeregistered []string
	}{
		{name: "deregistered after the listing is skipped", deregisterBefore: false},
		{name: "deregistered before the listing is dangling again", deregisterBefore: true, wantDeregistered: []string{Hostname + ":web:80"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, _, rec := newLifecycleBridge(t, Config{Cleanup: true})
			ext := &Service{ID: Hostname + ":web:80", Name: "web"}
			if tt.deregisterBefore {
				b.noteDeregistered(ext.ID)
			}
			listedAt := b.deregistrations
			if !tt.deregisterBefore {
				b.noteDeregistered(ext.ID)
			}

			b.removeDanglingServices([]*Service{ext}, listedAt)
			b.forgetDeregisteredUpTo(listedAt)

			_, deregistered, _ := rec.snapshot()
			assert.Equal(t, tt.wantDeregistered, deregistered)
			assert.Len(t, b.lastDeregistered, map[bool]int{true: 0, false: 1}[tt.deregisterBefore], "entries up to the listing are forgotten")
		})
	}
}

// Backends keep per-service state (etcd leases), so a refresh must not overlap another call for the same service.
func TestRefreshWaitsForOtherCallsOnTheSameService(t *testing.T) {
	b, docker, rec := newLifecycleBridge(t, Config{RefreshTtl: 30, RefreshInterval: 10})
	docker.put(webContainer("c1", "web", "80/tcp"))
	b.Add("c1")
	unlock := b.lockService(Hostname + ":web:80") // as a registration or deregistration in progress would

	refreshed := finishes(b.Refresh)
	select {
	case <-refreshed:
		t.Fatal("refresh ran while another call held the service")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	<-refreshed

	_, _, refreshes := rec.snapshot()
	assert.Equal(t, []string{Hostname + ":web:80"}, refreshes)
}
