package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	jsonp "github.com/buger/jsonparser"
	dockerapi "github.com/fsouza/go-dockerclient"
)

var serviceIDPattern = regexp.MustCompile(`^(.+?):([a-zA-Z0-9][a-zA-Z0-9_.-]+):[0-9]+(?::udp)?$`)

const logIgnored = "ignored:"

type Bridge struct {
	// Lock order: one container lock, then one service lock, then mu; mu is never held during a Docker or registry call.
	mu    sync.Mutex // guards the maps below
	locks map[string]*keyLock

	registry       RegistryAdapter
	docker         *dockerapi.Client
	services       map[string][]*Service
	deadContainers map[string]*DeadContainer
	config         Config

	// pendingDeregistrations holds services whose deregistration failed,
	// keyed by service ID, until a retry succeeds or gives up.
	pendingDeregistrations map[string]*pendingOp
	// pendingRegistrations holds services of running containers whose
	// registration failed, keyed by service ID, until a retry succeeds or the
	// container stops.
	pendingRegistrations map[string]*pendingOp

	deregistrations  uint64            // count of successful deregistrations, tracked only with -cleanup
	lastDeregistered map[string]uint64 // service ID -> deregistrations at its last successful deregistration

	now           func() time.Time // nil means time.Now; tests replace it
	dockerTimeout time.Duration    // zero means defaultDockerTimeout; tests lower it
}

// shortcut: fixed 10 s per Docker call, no flag; add one if operators need to tune it.
const defaultDockerTimeout = 10 * time.Second

type keyLock struct {
	sync.Mutex
	refs int
}

// maxDeregisterAttempts bounds retries of a failed deregistration, so a
// backend that reports an already-removed service as an error is not retried
// forever; -cleanup can still remove the entry later. Registrations have no
// limit: a running container should end up registered, and its pending
// registrations are dropped when it stops.
const maxDeregisterAttempts = 10

// Retries back off per entry, so bursts of events against an unavailable
// backend do not multiply backend calls.
const (
	initialRetryDelay = 30 * time.Second
	maxRetryDelay     = 5 * time.Minute
)

// pendingOp is a failed registry call waiting for its next retry.
type pendingOp struct {
	service     *Service
	containerID string
	attempts    int
	nextAttempt time.Time
}

type pendingKind int

const (
	pendingDeregister pendingKind = iota
	pendingRegister
)

// retryDelay is the wait after the given number of failed attempts:
// initialRetryDelay, doubling up to maxRetryDelay.
func retryDelay(attempts int) time.Duration {
	delay := initialRetryDelay
	for i := 1; i < attempts && delay < maxRetryDelay; i++ {
		delay *= 2
	}
	return min(delay, maxRetryDelay)
}

func (b *Bridge) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

func New(docker *dockerapi.Client, adapterURI string, config Config) (*Bridge, error) {
	uri, err := url.Parse(adapterURI)
	if err != nil {
		return nil, errors.New("bad adapter uri: " + adapterURI)
	}
	factory, found := AdapterFactories.Lookup(uri.Scheme)
	if !found {
		return nil, errors.New("unrecognized adapter: " + adapterURI)
	}

	log.Println("Using", uri.Scheme, "adapter:", uri)
	registry, err := factory.New(uri)
	if err != nil {
		return nil, err
	}
	return &Bridge{
		docker:         docker,
		config:         config,
		registry:       registry,
		services:       make(map[string][]*Service),
		deadContainers: make(map[string]*DeadContainer),

		pendingDeregistrations: make(map[string]*pendingOp),
		pendingRegistrations:   make(map[string]*pendingOp),
	}, nil
}

func (b *Bridge) Ping() error {
	return b.registry.Ping()
}

// Close releases the registry client when the adapter holds one.
func (b *Bridge) Close() error {
	if c, ok := b.registry.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// lockContainer serializes work on one container and returns its unlock.
func (b *Bridge) lockContainer(id string) func() {
	return b.lockKey("container:" + id)
}

// lockService serializes registry calls for one service with dangling-service cleanup.
func (b *Bridge) lockService(id string) func() {
	return b.lockKey("service:" + id)
}

func (b *Bridge) lockKey(key string) func() {
	b.mu.Lock()
	if b.locks == nil {
		b.locks = make(map[string]*keyLock)
	}
	l := b.locks[key]
	if l == nil {
		l = &keyLock{}
		b.locks[key] = l
	}
	l.refs++
	b.mu.Unlock()

	l.Lock()
	return func() {
		l.Unlock()
		b.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(b.locks, key)
		}
		b.mu.Unlock()
	}
}

func (b *Bridge) dockerContext() (context.Context, context.CancelFunc) {
	timeout := b.dockerTimeout
	if timeout == 0 {
		timeout = defaultDockerTimeout
	}
	return context.WithTimeout(context.Background(), timeout)
}

func (b *Bridge) inspectContainer(id string) (*dockerapi.Container, error) {
	ctx, cancel := b.dockerContext()
	defer cancel()
	return b.docker.InspectContainerWithOptions(dockerapi.InspectContainerOptions{ID: id, Context: ctx})
}

func (b *Bridge) listContainers(opts dockerapi.ListContainersOptions) ([]dockerapi.APIContainers, error) {
	ctx, cancel := b.dockerContext()
	defer cancel()
	opts.Context = ctx
	return b.docker.ListContainers(opts)
}

func (b *Bridge) Add(containerID string) {
	defer b.lockContainer(containerID)()
	b.retryContainer(containerID)
	b.add(containerID, false)
}

func (b *Bridge) Remove(containerID string) {
	defer b.lockContainer(containerID)()
	b.retryContainer(containerID)
	b.remove(containerID, true)
}

// RemoveOnExit inspects under the container lock, so a restart's Add cannot slip between decision and removal.
func (b *Bridge) RemoveOnExit(containerID string) {
	defer b.lockContainer(containerID)()
	b.retryContainer(containerID)
	switch b.exitAction(containerID) {
	case exitKeepRunning:
		return
	case exitDeregister:
		b.remove(containerID, true)
	default:
		b.remove(containerID, false)
	}
}

// RetryPending retries due entries of every container; events retry only their own container.
func (b *Bridge) RetryPending() {
	b.retryPending()
}

// retryPending must be called with no container lock held.
func (b *Bridge) retryPending() {
	for _, containerID := range b.dueContainers() {
		unlock := b.lockContainer(containerID)
		b.retryContainer(containerID)
		unlock()
	}
}

// retryContainer must be called with the container lock held.
func (b *Bridge) retryContainer(containerID string) {
	for _, op := range b.duePending(pendingDeregister, containerID) {
		b.retryDeregistration(op)
	}
	if ops := b.duePending(pendingRegister, containerID); len(ops) > 0 {
		b.retryRegistrations(containerID, ops)
	}
}

// pendingMap must be called with mu held.
func (b *Bridge) pendingMap(kind pendingKind) map[string]*pendingOp {
	if kind == pendingRegister {
		if b.pendingRegistrations == nil {
			b.pendingRegistrations = make(map[string]*pendingOp)
		}
		return b.pendingRegistrations
	}
	if b.pendingDeregistrations == nil {
		b.pendingDeregistrations = make(map[string]*pendingOp)
	}
	return b.pendingDeregistrations
}

func (b *Bridge) dueContainers() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock()
	seen := map[string]bool{}
	var ids []string
	for _, kind := range []pendingKind{pendingDeregister, pendingRegister} {
		for _, op := range b.pendingMap(kind) {
			if !seen[op.containerID] && !now.Before(op.nextAttempt) {
				seen[op.containerID] = true
				ids = append(ids, op.containerID)
			}
		}
	}
	return ids
}

func (b *Bridge) duePending(kind pendingKind, containerID string) []*pendingOp {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock()
	var due []*pendingOp
	for _, op := range b.pendingMap(kind) {
		if op.containerID == containerID && !now.Before(op.nextAttempt) {
			due = append(due, op)
		}
	}
	return due
}

// stillDue reports whether op is still queued and due; another goroutine may have retried it since duePending.
func (b *Bridge) stillDue(kind pendingKind, op *pendingOp) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pendingMap(kind)[op.service.ID] == op && !b.clock().Before(op.nextAttempt)
}

func (b *Bridge) retryDeregistration(op *pendingOp) {
	if !b.stillDue(pendingDeregister, op) {
		return
	}
	id := op.service.ID
	unlock := b.lockService(id)
	err := b.registry.Deregister(op.service)
	if err == nil {
		b.noteDeregistered(id)
	}
	unlock()

	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		delete(b.pendingDeregistrations, id)
		log.Println("removed on retry:", id)
		return
	}
	op.attempts++
	if op.attempts >= maxDeregisterAttempts {
		delete(b.pendingDeregistrations, id)
		log.Printf("deregister failed %d times, giving up: %s %v", op.attempts, id, err)
		return
	}
	op.nextAttempt = b.clock().Add(retryDelay(op.attempts))
	log.Println("deregister retry failed:", id, err)
}

// retryRegistrations never registers a container that is no longer running.
func (b *Bridge) retryRegistrations(containerID string, ops []*pendingOp) {
	isRunning, inspectErr := b.containerRunning(containerID)
	for _, op := range ops {
		if !b.stillDue(pendingRegister, op) {
			continue
		}
		switch {
		case inspectErr != nil:
			b.backOff(op)
			log.Println("register retry skipped, cannot inspect container:", shortID(containerID), inspectErr)
		case !isRunning:
			b.mu.Lock()
			delete(b.pendingRegistrations, op.service.ID)
			b.mu.Unlock()
			log.Println("dropped pending registration, container not running:", shortID(containerID), op.service.ID)
		default:
			b.retryRegistration(containerID, op)
		}
	}
}

func (b *Bridge) retryRegistration(containerID string, op *pendingOp) {
	defer b.lockService(op.service.ID)()
	if err := b.registry.Register(op.service); err != nil {
		b.backOff(op)
		log.Println("register retry failed:", op.service.ID, err)
		return
	}
	b.mu.Lock()
	b.recordRegistered(containerID, op.service)
	b.mu.Unlock()
	log.Println("added on retry:", shortID(containerID), op.service.ID)
}

func (b *Bridge) backOff(op *pendingOp) {
	b.mu.Lock()
	defer b.mu.Unlock()
	op.attempts++
	op.nextAttempt = b.clock().Add(retryDelay(op.attempts))
}

// recordRegistered must be called with mu held.
func (b *Bridge) recordRegistered(containerID string, service *Service) {
	delete(b.pendingMap(pendingRegister), service.ID)
	delete(b.pendingMap(pendingDeregister), service.ID)
	b.services[containerID] = append(b.services[containerID], service)
}

// containerRunning reports whether the container is running or restarting.
// A container that no longer exists is not running.
func (b *Bridge) containerRunning(containerID string) (bool, error) {
	container, err := b.inspectContainer(containerID)
	var noSuch *dockerapi.NoSuchContainer
	if errors.As(err, &noSuch) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return container.State.Running || container.State.Restarting, nil
}

// queueDeregistration must be called with mu held.
func (b *Bridge) queueDeregistration(service *Service) {
	b.pendingMap(pendingDeregister)[service.ID] = &pendingOp{service: service, containerID: service.Origin.ContainerID, attempts: 1, nextAttempt: b.clock().Add(retryDelay(1))}
}

// queueRegistration must be called with mu held.
func (b *Bridge) queueRegistration(containerID string, service *Service) {
	b.pendingMap(pendingRegister)[service.ID] = &pendingOp{service: service, containerID: containerID, attempts: 1, nextAttempt: b.clock().Add(retryDelay(1))}
}

func (b *Bridge) Refresh() {
	b.mu.Lock()
	for containerID, deadContainer := range b.deadContainers {
		deadContainer.TTL -= b.config.RefreshInterval
		if deadContainer.TTL <= 0 {
			delete(b.deadContainers, containerID)
		}
	}
	b.mu.Unlock()

	b.retryPending()

	for _, containerID := range b.registeredContainers() {
		b.refreshContainer(containerID)
	}
}

func (b *Bridge) registeredContainers() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	ids := make([]string, 0, len(b.services))
	for id := range b.services {
		ids = append(ids, id)
	}
	return ids
}

// containerServices returns a copy, so callers can use it without mu.
func (b *Bridge) containerServices(containerID string) []*Service {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.services[containerID])
}

// refreshContainer reads services under the container lock, so ones removed since Refresh started are skipped.
func (b *Bridge) refreshContainer(containerID string) {
	defer b.lockContainer(containerID)()
	for _, service := range b.containerServices(containerID) {
		unlock := b.lockService(service.ID)
		err := b.registry.Refresh(service)
		unlock()
		if err != nil {
			log.Println("refresh failed:", service.ID, err)
			continue
		}
		log.Println("refreshed:", shortID(containerID), service.ID)
	}
}

func (b *Bridge) Sync(quiet bool) error {
	b.retryPending()

	containers, err := b.listContainers(dockerapi.ListContainersOptions{})
	if err != nil {
		return fmt.Errorf("bridge: listing containers: %w", err)
	}

	log.Printf("Syncing services on %d containers", len(containers))

	// NOTE: This assumes reregistering will do the right thing, i.e. nothing..
	for _, listing := range containers {
		b.syncContainer(listing.ID, quiet)
	}

	if b.config.Cleanup {
		return b.cleanupStaleAndDangling()
	}
	return nil
}

// Reconcile catches up on missed events: Sync, then removal of tracked containers that are no longer running.
func (b *Bridge) Reconcile() error {
	if err := b.Sync(true); err != nil {
		return err
	}
	if b.config.Cleanup {
		return nil // Sync already removed stale services
	}
	return b.removeStopped()
}

// removeStopped removes tracked containers that are no longer listed as non-exited.
func (b *Bridge) removeStopped() error {
	filters := map[string][]string{"status": {"created", "restarting", "running", "paused"}}
	nonExited, err := b.listContainers(dockerapi.ListContainersOptions{Filters: filters})
	if err != nil {
		return fmt.Errorf("bridge: listing non-exited containers: %w", err)
	}
	b.removeStaleServices(nonExited)
	return nil
}

func (b *Bridge) syncContainer(containerID string, quiet bool) {
	defer b.lockContainer(containerID)()
	services := b.containerServices(containerID)
	if services == nil {
		b.add(containerID, quiet)
		return
	}
	b.syncRegisteredServices(services)
}

func (b *Bridge) syncRegisteredServices(services []*Service) {
	for _, service := range services {
		unlock := b.lockService(service.ID)
		err := b.registry.Register(service)
		if err == nil {
			b.mu.Lock()
			delete(b.pendingMap(pendingDeregister), service.ID)
			b.mu.Unlock()
		}
		unlock()
		if err != nil {
			log.Println("sync register failed:", service, err)
		}
	}
}

// cleanupStaleAndDangling returns Docker listing errors; registry listing errors are only logged.
func (b *Bridge) cleanupStaleAndDangling() error {
	log.Println("Listing non-exited containers")
	if err := b.removeStopped(); err != nil {
		return err
	}

	log.Println("Cleaning up dangling services")
	b.mu.Lock()
	listedAt := b.deregistrations
	b.mu.Unlock()
	extServices, err := b.registry.Services()
	if err != nil {
		log.Println("cleanup failed:", err)
		return nil
	}
	b.removeDanglingServices(extServices, listedAt)
	b.forgetDeregisteredUpTo(listedAt)
	return nil
}

// noteDeregistered lets cleanup skip services deregistered after it listed the registry.
func (b *Bridge) noteDeregistered(id string) {
	if !b.config.Cleanup {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lastDeregistered == nil {
		b.lastDeregistered = make(map[string]uint64)
	}
	b.deregistrations++
	b.lastDeregistered[id] = b.deregistrations
}

func (b *Bridge) deregisteredSince(id string, listedAt uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastDeregistered[id] > listedAt
}

func (b *Bridge) forgetDeregisteredUpTo(listedAt uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, n := range b.lastDeregistered {
		if n <= listedAt {
			delete(b.lastDeregistered, id)
		}
	}
}

func (b *Bridge) removeStaleServices(nonExited []dockerapi.APIContainers) {
	for _, listingID := range b.registeredContainers() {
		if !isContainerActive(listingID, nonExited) {
			log.Printf("stale: Removing service %s because it does not exist", listingID)
			b.RemoveOnExit(listingID) // synchronous, so shutdown waits for the deregistration
		}
	}
}

func isContainerActive(id string, containers []dockerapi.APIContainers) bool {
	for _, c := range containers {
		if id == c.ID {
			return true
		}
	}
	return false
}

func (b *Bridge) removeDanglingServices(extServices []*Service, listedAt uint64) {
	for _, extService := range extServices {
		matches := serviceIDPattern.FindStringSubmatch(extService.ID)
		if len(matches) != 3 || matches[1] != Hostname {
			continue
		}
		b.removeIfDangling(extService, matches[2], listedAt)
	}
}

func (b *Bridge) removeIfDangling(extService *Service, containerName string, listedAt uint64) {
	defer b.lockService(extService.ID)()
	if b.isServiceRegistered(extService.Name, containerName) || b.deregisteredSince(extService.ID, listedAt) {
		return
	}
	log.Println("dangling:", extService.ID)
	if err := b.registry.Deregister(extService); err != nil {
		log.Println("deregister failed:", extService.ID, err)
		return
	}
	log.Println(extService.ID, "removed")
}

// isServiceRegistered includes services of dead containers, which stay registered until their TTL expires.
func (b *Bridge) isServiceRegistered(name, containerName string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, listing := range b.services {
		if hasService(listing, name, containerName) {
			return true
		}
	}
	for _, dead := range b.deadContainers {
		if hasService(dead.Services, name, containerName) {
			return true
		}
	}
	return false
}

func hasService(services []*Service, name, containerName string) bool {
	for _, service := range services {
		if service.Name == name && service.Origin.container.Name[1:] == containerName {
			return true
		}
	}
	return false
}

// add must be called with the container lock held.
func (b *Bridge) add(containerID string, quiet bool) {
	b.mu.Lock()
	if d := b.deadContainers[containerID]; d != nil {
		b.services[containerID] = d.Services
		delete(b.deadContainers, containerID)
	}
	exists := b.services[containerID] != nil
	b.mu.Unlock()

	if exists {
		log.Println("container, ", shortID(containerID), ", already exists, ignoring")
		// Alternatively, remove and readd or resubmit.
		return
	}

	container, err := b.inspectContainer(containerID)
	if err != nil {
		log.Println("unable to inspect container:", shortID(containerID), err)
		return
	}

	ports := extractContainerPorts(container)

	if len(ports) == 0 && !quiet {
		log.Println(logIgnored, shortID(container.ID), "no published ports")
		return
	}

	servicePorts := b.filterPublishedPorts(ports, quiet, container.ID)

	isGroup := len(servicePorts) > 1
	for _, port := range servicePorts {
		service, err := b.newService(port, isGroup)
		if err != nil {
			log.Println(logIgnored, shortID(container.ID), "service on port", port.ExposedPort, err)
			continue
		}
		if service == nil {
			if !quiet {
				log.Println(logIgnored, shortID(container.ID), "service on port", port.ExposedPort)
			}
			continue
		}
		b.register(container.ID, service)
	}
}

// register leaves a service that already waits in the retry queue to its backoff.
func (b *Bridge) register(containerID string, service *Service) {
	b.mu.Lock()
	_, queued := b.pendingMap(pendingRegister)[service.ID]
	b.mu.Unlock()
	if queued {
		return
	}
	defer b.lockService(service.ID)()
	err := b.registry.Register(service)

	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		log.Println("register failed, will retry:", service, err)
		b.queueRegistration(containerID, service)
		return
	}
	b.recordRegistered(containerID, service)
	log.Println("added:", shortID(containerID), service.ID)
}

func extractContainerPorts(container *dockerapi.Container) map[string]ServicePort {
	ports := make(map[string]ServicePort)
	for port := range container.Config.ExposedPorts {
		published := []dockerapi.PortBinding{{HostIP: "0.0.0.0", HostPort: port.Port()}}
		ports[string(port)] = servicePort(container, port, published)
	}
	for port, published := range container.NetworkSettings.Ports {
		ports[string(port)] = servicePort(container, port, published)
	}
	return ports
}

func (b *Bridge) filterPublishedPorts(ports map[string]ServicePort, quiet bool, containerID string) map[string]ServicePort {
	servicePorts := make(map[string]ServicePort)
	for key, port := range ports {
		if !b.config.Internal && port.HostPort == "" {
			if !quiet {
				log.Println(logIgnored, shortID(containerID), "port", port.ExposedPort, "not published on host")
			}
			continue
		}
		servicePorts[key] = port
	}
	return servicePorts
}

func (b *Bridge) newService(port ServicePort, isgroup bool) (*Service, error) {
	container := port.container
	defaultName := strings.Split(path.Base(container.Config.Image), ":")[0]

	port, hostname := resolvePortHostIP(port)
	if b.config.HostIP != "" {
		port.HostIP = b.config.HostIP
	}

	metadata, metadataFromPort := serviceMetaData(container.Config, port.ExposedPort, port.PortType)

	if metadata["ignore"] != "" {
		return nil, nil
	}

	serviceName := metadata["name"]
	if serviceName == "" {
		if b.config.Explicit {
			return nil, nil
		}
		serviceName = defaultName
	}

	service := new(Service)
	service.Origin = port
	service.ID = hostname + ":" + container.Name[1:] + ":" + port.ExposedPort
	service.Name = serviceName
	if isgroup && !metadataFromPort["name"] {
		service.Name += "-" + port.ExposedPort
	}

	if b.config.Internal {
		service.IP = port.ExposedIP
		service.Port, _ = strconv.Atoi(port.ExposedPort)
	} else {
		service.IP = port.HostIP
		service.Port, _ = strconv.Atoi(port.HostPort)
	}

	b.resolveServiceIP(service, port, container)

	tags, err := b.serviceTags(metadata["tags"], container)
	if err != nil {
		return nil, err
	}
	service.Tags = tags
	if port.PortType == "udp" {
		service.Tags = append(service.Tags, "udp")
		service.ID += ":udp"
	}

	if id := metadata["id"]; id != "" {
		service.ID = id
	}

	delete(metadata, "id")
	delete(metadata, "tags")
	delete(metadata, "name")
	service.Attrs = metadata
	service.TTL = b.config.RefreshTTL

	return service, nil
}

func (b *Bridge) serviceTags(serviceTags string, container *dockerapi.Container) ([]string, error) {
	forceTags := b.config.ForceTags
	if len(forceTags) != 0 {
		var err error
		forceTags, err = executeTagTemplate(forceTags, container)
		if err != nil {
			return nil, fmt.Errorf("force tags template failed: %w", err)
		}
	}
	if len(serviceTags) != 0 {
		var err error
		serviceTags, err = executeTagTemplate(serviceTags, container)
		if err != nil {
			return nil, fmt.Errorf("service tags template failed: %w", err)
		}
	}
	tags := parseEscapedComma(serviceTags)
	if b.config.TrimServiceTags {
		for i, tag := range tags {
			tags[i] = strings.TrimSpace(tag)
		}
	}
	return append(tags, parseEscapedComma(forceTags)...), nil
}

// resolvePortHostIP resolves 0.0.0.0 host bindings to the actual host IP
// and returns the updated port along with the hostname used for service IDs.
func resolvePortHostIP(port ServicePort) (ServicePort, string) {
	hostname := Hostname
	if hostname == "" {
		hostname = port.HostIP
	}
	if port.HostIP == "0.0.0.0" {
		if ip, err := net.ResolveIPAddr("ip", hostname); err == nil {
			port.HostIP = ip.String()
		}
	}
	return port, hostname
}

// resolveServiceIP applies IP override options in priority order:
// IPFromContainer → UseIPFromLabel → container NetworkMode.
func (b *Bridge) resolveServiceIP(service *Service, port ServicePort, container *dockerapi.Container) {
	if b.config.IPFromContainer {
		service.IP = port.ExposedIP
	}

	if b.config.UseIPFromLabel != "" {
		containerIP := container.Config.Labels[b.config.UseIPFromLabel]
		if containerIP != "" {
			if slashIndex := strings.LastIndex(containerIP, "/"); slashIndex > -1 {
				service.IP = containerIP[:slashIndex]
			} else {
				service.IP = containerIP
			}
			log.Println("using container IP " + service.IP + " from label '" + b.config.UseIPFromLabel + "'")
		} else {
			log.Println("Label '" + b.config.UseIPFromLabel + "' not found in container configuration")
		}
	}

	// NetworkMode can point to another container (kubernetes pods)
	if strings.HasPrefix(container.HostConfig.NetworkMode, "container:") {
		networkContainerID := strings.Split(container.HostConfig.NetworkMode, ":")[1]
		log.Println(service.Name + ": detected container NetworkMode, linked to: " + shortID(networkContainerID))
		networkContainer, err := b.inspectContainer(networkContainerID)
		if err != nil {
			log.Println("unable to inspect network container:", shortID(networkContainerID), err)
			return
		}
		service.IP = networkContainer.NetworkSettings.IPAddress
		log.Println(service.Name + ": using network container IP " + service.IP)
	}
}

func executeTagTemplate(tmplStr string, container *dockerapi.Container) (string, error) {
	tmpl, err := template.New("tags").Funcs(buildTagFuncMap()).Parse(tmplStr)
	if err != nil {
		return "", err
	}

	var buf bytes.Buffer
	if err = tmpl.Execute(&buf, container); err != nil {
		return "", err
	}

	return buf.String(), nil
}

func buildTagFuncMap() template.FuncMap {
	return template.FuncMap{
		"strSlice":          tmplStrSlice,
		"sIndex":            tmplSIndex,
		"mIndex":            func(k string, m map[string]string) string { return m[k] },
		"toUpper":           strings.ToUpper,
		"toLower":           strings.ToLower,
		"replace":           func(n int, old, repl, v string) string { return strings.Replace(v, old, repl, n) },
		"join":              func(sep string, s []string) string { return strings.Join(s, sep) },
		"split":             func(sep, v string) []string { return strings.Split(v, sep) },
		"splitIndex":        tmplSplitIndex,
		"matchFirstElement": tmplMatchFirst,
		"matchAllElements":  tmplMatchAll,
		"httpGet":           tmplHTTPGet,
		"jsonParse":         tmplJSONParse,
	}
}

func tmplStrSlice(v string, i ...int) string {
	if len(i) == 1 {
		if len(v) >= i[0] {
			return v[i[0]:]
		}
		return v
	}
	if len(i) == 2 && len(v) >= i[0] && len(v) >= i[1] {
		if i[0] == 0 {
			return v[:i[1]]
		}
		if i[1] < i[0] {
			return v[i[0]:]
		}
		return v[i[0]:i[1]]
	}
	return v
}

func tmplSIndex(i int, s []string) string {
	if i < 0 {
		i *= -1
		if i >= len(s) {
			return s[0]
		}
		return s[len(s)-i]
	}
	if i >= len(s) {
		return s[len(s)-1]
	}
	return s[i]
}

func tmplSplitIndex(i int, sep, v string) string {
	l := strings.Split(v, sep)
	if i < 0 {
		i *= -1
		if i >= len(l) {
			return l[0]
		}
		return l[len(l)-i]
	}
	if i >= len(l) {
		return l[len(l)-1]
	}
	return l[i]
}

func tmplMatchFirst(r string, s []string) string {
	re := regexp.MustCompile(r)
	for _, e := range s {
		if re.MatchString(e) {
			return e
		}
	}
	return ""
}

func tmplMatchAll(r string, s []string) []string {
	var m []string
	re := regexp.MustCompile(r)
	for _, e := range s {
		if re.MatchString(e) {
			m = append(m, e)
		}
	}
	return m
}

// maxHTTPGetBody bounds what httpGet reads; tag content is small.
const maxHTTPGetBody = 1 << 20

const httpGetTimeout = 10 * time.Second

func tmplHTTPGet(url string) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), httpGetTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		log.Printf("httpGet template function encountered an error while executing HTTP request: %v", err)
		return []byte("")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("httpGet template function encountered an error while executing HTTP request: %v", err)
		return []byte("")
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		log.Printf("httpGet template function received HTTP status %d", res.StatusCode)
		return []byte("")
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxHTTPGetBody+1))
	if err != nil {
		log.Printf("httpGet template function encountered an error while reading HTTP body payload: %v", err)
		return []byte("")
	}
	if len(body) > maxHTTPGetBody {
		log.Printf("httpGet template function ignored a response larger than %d bytes", maxHTTPGetBody)
		return []byte("")
	}
	return body
}

func tmplJSONParse(b []byte, k string) string {
	keys := strings.Split(k, "::")
	js, _, _, err := jsonp.Get(b, keys...)
	if err != nil {
		log.Printf("jsonParse template function encountered an error while parsing JSON object %v: %v", keys, err)
	}
	return string(js)
}

// remove must be called with the container lock held.
func (b *Bridge) remove(containerID string, deregister bool) {
	b.mu.Lock()
	for id, pending := range b.pendingMap(pendingRegister) {
		if pending.containerID == containerID {
			delete(b.pendingRegistrations, id)
		}
	}
	services := b.services[containerID]
	var deadServices []*Service
	if d := b.deadContainers[containerID]; d != nil && deregister {
		deadServices = d.Services
		delete(b.deadContainers, containerID)
	} else if !deregister && b.config.RefreshTTL != 0 && services != nil {
		// need to stop the refreshing, but can't delete it yet
		b.deadContainers[containerID] = &DeadContainer{b.config.RefreshTTL, services}
	}
	if !deregister {
		delete(b.services, containerID)
	}
	b.mu.Unlock()
	if !deregister {
		return
	}

	// Services stay listed until deregistered, so dangling cleanup does not deregister them too.
	b.deregisterAll(containerID, services)
	b.deregisterAll(containerID, deadServices)
	b.mu.Lock()
	delete(b.services, containerID)
	b.mu.Unlock()
}

func (b *Bridge) deregisterAll(containerID string, services []*Service) {
	for _, service := range services {
		unlock := b.lockService(service.ID)
		err := b.registry.Deregister(service)
		if err == nil {
			b.noteDeregistered(service.ID)
		}
		unlock()
		if err != nil {
			log.Println("deregister failed, will retry:", service.ID, err)
			b.mu.Lock()
			b.queueDeregistration(service)
			b.mu.Unlock()
			continue
		}
		log.Println("removed:", shortID(containerID), service.ID)
	}
}

// bit set on ExitCode if it represents an exit via a signal
var dockerSignaledBit = 128

type exitAction int

const (
	exitKeepRegistered exitAction = iota // stop tracking, keep the registry entry
	exitDeregister                       // deregister the services
	exitKeepRunning                      // the container runs again: change nothing
)

// exitAction decides what a "die" event does with the container's services.
// A container that is running or restarting again (restart policy, docker
// restart) keeps its registration in every -deregister mode.
func (b *Bridge) exitAction(containerID string) exitAction {
	always := b.config.DeregisterCheck == "always"
	container, err := b.inspectContainer(containerID)
	var noSuch *dockerapi.NoSuchContainer
	if errors.As(err, &noSuch) {
		// the container has already been removed from Docker
		// e.g. probabably run with "--rm" to remove immediately
		// so its exit code is not accessible
		log.Printf("registrator: container %v was removed, could not fetch exit code", shortID(containerID))
		return exitDeregister
	}

	switch {
	case err != nil && always:
		log.Printf("registrator: error fetching status for container %v on \"die\" event, deregistering: %v\n", shortID(containerID), err)
		return exitDeregister
	case err != nil:
		log.Printf("registrator: error fetching status for container %v on \"die\" event: %v\n", shortID(containerID), err)
		return exitKeepRegistered
	case container.State.Running || container.State.Restarting:
		log.Printf("registrator: not removing container %v, still running", shortID(containerID))
		return exitKeepRunning
	case always:
		return exitDeregister
	case container.State.ExitCode == 0:
		return exitDeregister
	case container.State.ExitCode&dockerSignaledBit == dockerSignaledBit:
		return exitDeregister
	}
	return exitKeepRegistered
}

var Hostname string

func init() {
	// It's ok for Hostname to ultimately be an empty string
	// An empty string will fall back to trying to make a best guess
	Hostname, _ = os.Hostname()
}
