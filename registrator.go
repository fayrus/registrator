package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fayrus/registrator/internal/bridge"
	dockerapi "github.com/fsouza/go-dockerclient"
)

var Version string

var hostIP = flag.String("ip", "", "IP for ports mapped to the host")
var internal = flag.Bool("internal", false, "Use internal ports instead of published ones")
var explicit = flag.Bool("explicit", false, "Only register containers which have SERVICE_NAME label set")
var useIPFromLabel = flag.String("useIpFromLabel", "", "Use IP which is stored in a label assigned to the container")
var ipFromContainer = flag.Bool("ip-from-container", false, "Use container IP instead of host IP for service registration")
var refreshInterval = flag.Int("ttl-refresh", 0, "Frequency with which service TTLs are refreshed")
var refreshTTL = flag.Int("ttl", 0, "TTL for services (default is no expiry)")
var forceTags = flag.String("tags", "", "Append tags for all registered services (supports Go template)")
var trimServiceTags = flag.Bool("trim-service-tags", false, "Trim leading and trailing whitespace from each container service tag")
var resyncInterval = flag.Int("resync", 0, "Frequency with which services are resynchronized")
var deregister = flag.String("deregister", "always", "Deregister exited services \"always\" or \"on-success\"")
var retryAttempts = flag.Int("retry-attempts", 0, "Max retry attempts to establish a connection with the backend. Use -1 for infinite retries")
var retryInterval = flag.Int("retry-interval", 2000, "Interval (in millisecond) between retry-attempts.")
var cleanup = flag.Bool("cleanup", false, "Remove dangling services")

func assert(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func connectWithRetry(docker *dockerapi.Client, adapterURI string, config bridge.Config, retryAttempts int, retryInterval time.Duration) (*bridge.Bridge, error) {
	attempt := 0
	for {
		log.Printf("Connecting to backend (%v/%v)", attempt, retryAttempts)

		b, err := bridge.New(docker, adapterURI, config)
		if err == nil {
			err = b.Ping()
			if err == nil {
				return b, nil
			}
			// Each attempt builds a new client; release the failed one.
			if cerr := b.Close(); cerr != nil {
				log.Printf("Closing failed backend client: %v", cerr)
			}
		}
		if retryAttempts != -1 && attempt >= retryAttempts {
			return nil, err
		}

		time.Sleep(retryInterval)
		attempt++
	}
}

func validateArgs() {
	if flag.NArg() == 0 {
		fmt.Fprint(os.Stderr, "Missing required argument for registry URI.\n\n")
		flag.Usage()
		os.Exit(2)
	}
	if flag.NArg() > 1 {
		fmt.Fprintln(os.Stderr, "Extra unparsed arguments:")
		fmt.Fprintln(os.Stderr, " ", strings.Join(flag.Args()[1:], " "))
		fmt.Fprint(os.Stderr, "Options should come before the registry URI argument.\n\n")
		flag.Usage()
		os.Exit(2)
	}
}

func validateFlags() error {
	if *refreshTTL < 0 || *refreshInterval < 0 || *resyncInterval < 0 {
		return errors.New("-ttl, -ttl-refresh and -resync must not be negative")
	}
	if (*refreshTTL == 0 && *refreshInterval > 0) || (*refreshTTL > 0 && *refreshInterval == 0) {
		return errors.New("-ttl and -ttl-refresh must be specified together or not at all")
	}
	if *refreshTTL > 0 && *refreshTTL <= *refreshInterval {
		return errors.New("-ttl must be greater than -ttl-refresh")
	}
	if *retryInterval <= 0 {
		return errors.New("-retry-interval must be greater than 0")
	}
	if *deregister != "always" && *deregister != "on-success" {
		return errors.New("-deregister must be \"always\" or \"on-success\"")
	}
	return nil
}

func setupDockerHost() {
	if os.Getenv("DOCKER_HOST") != "" {
		return
	}
	if runtime.GOOS != "windows" {
		_ = os.Setenv("DOCKER_HOST", "unix:///tmp/docker.sock")
	} else {
		_ = os.Setenv("DOCKER_HOST", "npipe:////./pipe/docker_engine")
	}
}

// dockerEventBuffer is how many Docker events can queue while the event loop
// is busy. go-dockerclient drops an event when the listener channel is full,
// so an unbuffered channel loses every event that arrives between receives.
const dockerEventBuffer = 1024

// newEventsChannel returns the channel registered as Docker event listener.
func newEventsChannel() chan *dockerapi.APIEvents {
	return make(chan *dockerapi.APIEvents, dockerEventBuffer)
}

// startTicker runs fn every interval until quit is closed; wg tracks the running tick.
func startTicker(interval time.Duration, fn func(), quit <-chan struct{}, wg *sync.WaitGroup) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				fn()
			case <-quit:
				return
			}
		}
	}()
}

// shortcut: fixed interval without a flag; add one if operators need to tune it.
const pendingRetryInterval = 30 * time.Second

// maxReconnectDelay caps the backoff between attempts to reach Docker again.
const maxReconnectDelay = 30 * time.Second

const dockerPingTimeout = 10 * time.Second

func reconnectDelay(attempt int) time.Duration {
	return min(time.Second<<min(attempt, 5), maxReconnectDelay) // capped shift cannot overflow
}

type eventSource interface {
	AddEventListener(listener chan<- *dockerapi.APIEvents) error
	RemoveEventListener(listener chan *dockerapi.APIEvents) error
	PingWithContext(ctx context.Context) error
}

type eventHandler interface {
	Add(containerID string)
	RemoveOnExit(containerID string)
	Reconcile() error
}

// eventWatcher dispatches Docker events and reconnects when go-dockerclient closes the stream.
type eventWatcher struct {
	docker   eventSource
	bridge   eventHandler
	delay    func(attempt int) time.Duration
	handlers sync.WaitGroup
}

// run returns when ctx is done; call wait afterwards for handlers still running.
func (w *eventWatcher) run(ctx context.Context, events chan *dockerapi.APIEvents) {
	for {
		select {
		case <-ctx.Done():
			w.stopListening(events)
			return
		case msg, ok := <-events:
			if !ok {
				log.Println("Docker event stream closed, reconnecting ...")
				if events = w.reconnect(ctx); events == nil {
					return
				}
				continue
			}
			w.dispatch(msg)
		}
	}
}

func (w *eventWatcher) dispatch(msg *dockerapi.APIEvents) {
	var handle func(string)
	switch msg.Status {
	case "start":
		handle = w.bridge.Add
	case "die":
		handle = w.bridge.RemoveOnExit
	default:
		return
	}
	w.handlers.Add(1)
	go func() {
		defer w.handlers.Done()
		handle(msg.ID)
	}()
}

// reconnect returns a new listener once Docker answers and the resync succeeds, or nil when ctx is done first.
func (w *eventWatcher) reconnect(ctx context.Context) chan *dockerapi.APIEvents {
	var events chan *dockerapi.APIEvents
	listen := func() (err error) {
		events, err = w.listen(ctx)
		return err
	}
	if !w.retry(ctx, "Docker is unreachable", listen) {
		return nil
	}
	log.Println("Reconnected to Docker events, resynchronizing services")
	// Events missed while disconnected are not replayed, so the resync is retried until it succeeds.
	if !w.retry(ctx, "Resync after reconnect failed", w.bridge.Reconcile) {
		w.stopListening(events)
		return nil
	}
	return events
}

// retry calls fn with backoff until it succeeds (true) or ctx is done (false).
func (w *eventWatcher) retry(ctx context.Context, failure string, fn func() error) bool {
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil {
			return true
		}
		log.Printf("%s (attempt %d): %v", failure, attempt+1, err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(w.delay(attempt)):
		}
	}
}

func (w *eventWatcher) stopListening(events chan *dockerapi.APIEvents) {
	if err := w.docker.RemoveEventListener(events); err != nil {
		log.Println("Removing Docker event listener:", err)
	}
}

func (w *eventWatcher) listen(ctx context.Context) (chan *dockerapi.APIEvents, error) {
	pingCtx, cancel := context.WithTimeout(ctx, dockerPingTimeout)
	defer cancel()
	if err := w.docker.PingWithContext(pingCtx); err != nil {
		return nil, err
	}
	events := newEventsChannel()
	if err := w.docker.AddEventListener(events); err != nil {
		return nil, err
	}
	return events, nil
}

func (w *eventWatcher) wait() {
	w.handlers.Wait()
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(Version)
		os.Exit(0)
	}
	log.Printf("Starting registrator %s ...", Version)

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage of %s:\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "  %s [options] <registry URI>\n\n", os.Args[0])
		flag.PrintDefaults()
	}

	flag.Parse()
	validateArgs()

	if *hostIP != "" {
		log.Println("Forcing host IP to", *hostIP)
	}

	assert(validateFlags())
	setupDockerHost()

	docker, err := dockerapi.NewClientFromEnv()
	assert(err)

	b, err := connectWithRetry(docker, flag.Arg(0), bridge.Config{
		HostIP:          *hostIP,
		Internal:        *internal,
		Explicit:        *explicit,
		UseIPFromLabel:  *useIPFromLabel,
		IPFromContainer: *ipFromContainer,
		ForceTags:       *forceTags,
		TrimServiceTags: *trimServiceTags,
		RefreshTTL:      *refreshTTL,
		RefreshInterval: *refreshInterval,
		DeregisterCheck: *deregister,
		Cleanup:         *cleanup,
	}, *retryAttempts, time.Duration(*retryInterval)*time.Millisecond)
	assert(err)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Start event listener before listing containers to avoid missing anything
	events := newEventsChannel()
	assert(docker.AddEventListener(events))
	log.Println("Listening for Docker events ...")

	assert(b.Sync(false))

	var tickers sync.WaitGroup
	quit := make(chan struct{})
	startTicker(time.Duration(*refreshInterval)*time.Second, b.Refresh, quit, &tickers)
	startTicker(time.Duration(*resyncInterval)*time.Second, func() {
		if err := b.Sync(true); err != nil {
			log.Println("Resync skipped:", err)
		}
	}, quit, &tickers)
	// Retries failed registrations even when -ttl-refresh and -resync are disabled; entries keep their own backoff.
	startTicker(pendingRetryInterval, b.RetryPending, quit, &tickers)

	watcher := &eventWatcher{docker: docker, bridge: b, delay: reconnectDelay}
	watcher.run(ctx, events)
	stop() // a second signal now terminates immediately

	log.Println("Shutting down, waiting for running registry calls ...")
	close(quit)
	tickers.Wait()
	watcher.wait()
	if err := b.Close(); err != nil {
		log.Println("Closing backend client:", err)
	}
	log.Println("Stopped; services stay registered")
}
