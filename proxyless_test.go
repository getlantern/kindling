package kindling

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.getoutline.org/sdk/transport"
)

// errStubDialed marks "the strategy search finished and its dialer was used",
// which is otherwise indistinguishable from a search failure at the call site.
var errStubDialed = errors.New("stub: dialed")

type dialedStreamDialer struct{}

func (dialedStreamDialer) DialStream(context.Context, string) (transport.StreamConn, error) {
	return nil, errStubDialed
}

var errNoSmartTransport = errors.New("no smart transport registered")

// dialSmart drives the proxyless transport, which is what triggers its lazy
// strategy search, and returns the resulting error. Safe to call from a
// spawned goroutine — it reports failures as errors rather than via t.Fatalf.
func dialSmart(t *testing.T, k Kindling, addr string) error {
	t.Helper()
	return dialSmartCtx(t, context.Background(), k, addr)
}

func dialSmartCtx(t *testing.T, ctx context.Context, k Kindling, addr string) error {
	t.Helper()
	for _, tr := range k.(*kindling).transports {
		if tr.Name() == string(TransportSmart) {
			_, err := tr.NewRoundTripper(ctx, addr)
			return err
		}
	}
	return errNoSmartTransport
}

// stubSearch swaps the strategy search for fn and restores it after the test.
//
// A test whose fn blocks must ensure every search it started has entered fn
// before returning: an abandoned search keeps running, and the restore here
// would otherwise race its read of the seam.
func stubSearch(t *testing.T, fn func(domain string) (transport.StreamDialer, error)) {
	t.Helper()
	orig := newSmartDialerFn
	newSmartDialerFn = func(
		_ context.Context,
		_ io.Writer,
		_ []byte,
		_ transport.StreamDialer,
		_ transport.PacketDialer,
		domains ...string,
	) (transport.StreamDialer, error) {
		// An error rather than t.Errorf and a fallthrough: indexing domains[0]
		// on an empty slice would panic and bury whatever really went wrong.
		if len(domains) != 1 {
			return nil, fmt.Errorf("search got %d domains, want exactly 1 (searches are per domain): %v",
				len(domains), domains)
		}
		return fn(domains[0])
	}
	t.Cleanup(func() { newSmartDialerFn = orig })
}

// A censored network turns the strategy search into seconds of live probing.
// Construction must not pay for it: callers on a start deadline (the iOS
// NEPacketTunnelProvider, ~7.5s) were killed mid-search — engineering#3822.
func TestWithProxyless_SlowSearchDoesNotBlockConstruction(t *testing.T) {
	const searchDelay = 3 * time.Second
	stubSearch(t, func(string) (transport.StreamDialer, error) {
		time.Sleep(searchDelay)
		return dialedStreamDialer{}, nil
	})

	start := time.Now()
	k, err := NewKindling("test", WithProxyless("example.com"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > searchDelay/4 {
		t.Fatalf("NewKindling() took %v with a %v search; want it to return without waiting", elapsed, searchDelay)
	}

	// The search still has to produce a working dialer, just off the
	// construction path.
	if err := dialSmart(t, k, "example.com:443"); !errors.Is(err, errStubDialed) {
		t.Errorf("dial error = %v; want %v", err, errStubDialed)
	}
}

// A caller that cannot wait out the search must be able to give up on its own
// context instead of inheriting the search's timeline.
func TestWithProxyless_DialRespectsCallerDeadline(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	stubSearch(t, func(string) (transport.StreamDialer, error) {
		close(entered)
		<-release
		return dialedStreamDialer{}, nil
	})

	k, err := NewKindling("test", WithProxyless("example.com"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := dialSmartCtx(t, ctx, k, "example.com:443"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("dial error = %v; want %v", err, context.DeadlineExceeded)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("dial took %v; want it bounded by the caller's 50ms deadline", elapsed)
	}

	// The abandoned search runs on regardless — that is the design. Let it
	// finish before the seam is restored.
	<-entered
	close(release)
}

// The search is conjunctive, so one dialer covering several domains fails
// whenever any single domain is blocked. Searching per domain keeps a blocked
// api.getiantem.org from taking a reachable df.iantem.io down with it.
func TestWithProxyless_BlockedDomainDoesNotSinkSibling(t *testing.T) {
	stubSearch(t, func(domain string) (transport.StreamDialer, error) {
		if domain == "blocked.example" {
			return nil, errors.New("probe failed")
		}
		return dialedStreamDialer{}, nil
	})

	k, err := NewKindling("test", WithProxyless("reachable.example", "blocked.example"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}

	if err := dialSmart(t, k, "reachable.example:443"); !errors.Is(err, errStubDialed) {
		t.Errorf("reachable dial error = %v; want %v", err, errStubDialed)
	}
	if err := dialSmart(t, k, "blocked.example:443"); err == nil || !strings.Contains(err.Error(), "probe failed") {
		t.Errorf("blocked dial error = %v; want the search failure", err)
	}
}

// Concurrent dials must share one search: a search probes the whole strategy
// space, and several at once overran the iOS extension's 50 MB jetsam cap.
func TestWithProxyless_SearchIsSingleFlight(t *testing.T) {
	var searches atomic.Int32
	var failing atomic.Bool // succeeding dials, so none counts toward eviction
	release := make(chan struct{})
	stubSearch(t, func(string) (transport.StreamDialer, error) {
		searches.Add(1)
		<-release
		return switchableDialer{&failing}, nil
	})

	k, err := NewKindling("test", WithProxyless("example.com"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}

	const dialers = 8
	dispatched := make(chan struct{}, dialers)
	var wg sync.WaitGroup
	errs := make([]error, dialers)
	for i := range dialers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dispatched <- struct{}{}
			errs[i] = dialSmart(t, k, "example.com:443")
		}()
	}
	// Wait for every dial to be dispatched rather than sleeping a fixed span.
	// The assertion holds either way: a dial that lands after the search has
	// finished gets the cached dialer, so it still starts no second search.
	for range dialers {
		<-dispatched
	}
	close(release)
	wg.Wait()

	if got := searches.Load(); got != 1 {
		t.Errorf("searches = %d; want 1 shared by all %d dials", got, dialers)
	}
	for i, err := range errs {
		if err != nil {
			t.Errorf("dial %d error = %v; want the search's dialer to succeed", i, err)
		}
	}
}

// A successful search is reused; a failed one is deliberately forgotten so a
// domain blocked at first contact recovers without rebuilding kindling.
func TestWithProxyless_FailedSearchRetriesAndSuccessCaches(t *testing.T) {
	var searches atomic.Int32
	stubSearch(t, func(string) (transport.StreamDialer, error) {
		if searches.Add(1) <= 2 {
			return nil, errors.New("probe failed")
		}
		return dialedStreamDialer{}, nil
	})

	k, err := NewKindling("test", WithProxyless("example.com"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}

	for i := range 2 {
		if err := dialSmart(t, k, "example.com:443"); err == nil || !strings.Contains(err.Error(), "probe failed") {
			t.Fatalf("dial %d error = %v; want the search failure", i, err)
		}
	}
	if got := searches.Load(); got != 2 {
		t.Fatalf("searches after two failed dials = %d; want 2 (a failure must not be cached)", got)
	}

	for i := range 2 {
		if err := dialSmart(t, k, "example.com:443"); !errors.Is(err, errStubDialed) {
			t.Fatalf("dial %d after recovery: error = %v; want %v", i, err, errStubDialed)
		}
	}
	if got := searches.Load(); got != 3 {
		t.Errorf("searches after recovery = %d; want 3 (a success must be cached)", got)
	}
}

// An address with no matching search falls back to the first configured
// domain's dialer rather than failing outright.
func TestWithProxyless_UnknownHostUsesFirstDomain(t *testing.T) {
	var searched []string
	var mu sync.Mutex
	stubSearch(t, func(domain string) (transport.StreamDialer, error) {
		mu.Lock()
		searched = append(searched, domain)
		mu.Unlock()
		return dialedStreamDialer{}, nil
	})

	k, err := NewKindling("test", WithProxyless("first.example", "second.example"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}
	if err := dialSmart(t, k, "unlisted.example:443"); !errors.Is(err, errStubDialed) {
		t.Fatalf("dial error = %v; want %v", err, errStubDialed)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(searched) != 1 || searched[0] != "first.example" {
		t.Errorf("searched = %v; want only [first.example]", searched)
	}
}

func TestWithProxyless_NoDomains_ReturnsError(t *testing.T) {
	if _, err := NewKindling("test", WithProxyless()); err == nil {
		t.Error("NewKindling(WithProxyless()) = nil error; want an error")
	}
}

// switchableDialer fails while failing is set and otherwise returns a pipe.
type switchableDialer struct{ failing *atomic.Bool }

var errStrategyBroken = errors.New("stub: strategy no longer works")

func (d switchableDialer) DialStream(context.Context, string) (transport.StreamConn, error) {
	if d.failing.Load() {
		return nil, errStrategyBroken
	}
	c, peer := net.Pipe()
	_ = peer.Close()
	return pipeStreamConn{c}, nil
}

type pipeStreamConn struct{ net.Conn }

func (pipeStreamConn) CloseRead() error  { return nil }
func (pipeStreamConn) CloseWrite() error { return nil }

// A cached strategy can stop working for every dial, e.g. disorder once a VPN
// routes the base dialer through a local proxy. After maxCachedDialFailures in
// a row it is forgotten, and the next dial searches again.
func TestWithProxyless_FailingStrategyIsSearchedAgain(t *testing.T) {
	var searches atomic.Int32
	var failing atomic.Bool
	stubSearch(t, func(string) (transport.StreamDialer, error) {
		searches.Add(1)
		return switchableDialer{&failing}, nil
	})
	k, err := NewKindling("test", WithProxyless("example.com"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}

	if err := dialSmart(t, k, "example.com:443"); err != nil {
		t.Fatalf("first dial error = %v", err)
	}
	failing.Store(true)
	for i := range maxCachedDialFailures {
		if err := dialSmart(t, k, "example.com:443"); !errors.Is(err, errStrategyBroken) {
			t.Fatalf("failing dial %d error = %v; want %v", i, err, errStrategyBroken)
		}
	}
	if got := searches.Load(); got != 1 {
		t.Fatalf("searches before the threshold is crossed by a new dial = %d; want 1", got)
	}
	failing.Store(false)
	if err := dialSmart(t, k, "example.com:443"); err != nil {
		t.Fatalf("dial after re-search error = %v", err)
	}
	if got := searches.Load(); got != 2 {
		t.Errorf("searches = %d; want 2 (the failing strategy must be searched again)", got)
	}
}

// Failures separated by a success don't add up: an occasional failed dial is
// the network, not the strategy.
func TestWithProxyless_SuccessResetsFailureRun(t *testing.T) {
	var searches atomic.Int32
	var failing atomic.Bool
	stubSearch(t, func(string) (transport.StreamDialer, error) {
		searches.Add(1)
		return switchableDialer{&failing}, nil
	})
	k, err := NewKindling("test", WithProxyless("example.com"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}
	for round := range 3 {
		failing.Store(true)
		for range maxCachedDialFailures - 1 {
			_ = dialSmart(t, k, "example.com:443")
		}
		failing.Store(false)
		if err := dialSmart(t, k, "example.com:443"); err != nil {
			t.Fatalf("round %d: successful dial error = %v", round, err)
		}
	}
	if got := searches.Load(); got != 1 {
		t.Errorf("searches = %d; want 1 (no run reached %d failures)", got, maxCachedDialFailures)
	}
}

// A dial whose caller gave up says nothing about the strategy.
func TestWithProxyless_CanceledDialsDontCount(t *testing.T) {
	var searches atomic.Int32
	var failing atomic.Bool
	failing.Store(true)
	stubSearch(t, func(string) (transport.StreamDialer, error) {
		searches.Add(1)
		return switchableDialer{&failing}, nil
	})
	k, err := NewKindling("test", WithProxyless("example.com"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}
	// Prime the cache with a live context so the search itself isn't abandoned.
	_ = dialSmart(t, k, "example.com:443")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range maxCachedDialFailures * 2 {
		_ = dialSmartCtx(t, ctx, k, "example.com:443")
	}
	// A live dial joins any search the canceled ones started, so a wrongly
	// counted failure shows up in searches rather than racing the check.
	failing.Store(false)
	if err := dialSmart(t, k, "example.com:443"); err != nil {
		t.Fatalf("live dial error = %v", err)
	}
	if got := searches.Load(); got != 1 {
		t.Errorf("searches = %d; want 1 (canceled dials must not count)", got)
	}
}

// A host that isn't configured borrows the first domain's strategy; its
// failures must not evict that strategy, which re-searching can't fix for it.
func TestWithProxyless_FallbackHostFailuresDontEvict(t *testing.T) {
	var searches atomic.Int32
	var failing atomic.Bool
	failing.Store(true)
	stubSearch(t, func(string) (transport.StreamDialer, error) {
		searches.Add(1)
		return switchableDialer{&failing}, nil
	})
	k, err := NewKindling("test", WithProxyless("example.com"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}
	for range maxCachedDialFailures * 2 {
		_ = dialSmart(t, k, "unlisted.example.org:443")
	}
	failing.Store(false)
	if err := dialSmart(t, k, "example.com:443"); err != nil {
		t.Fatalf("configured dial error = %v", err)
	}
	if got := searches.Load(); got != 1 {
		t.Errorf("searches = %d; want 1 (fallback dials must not count)", got)
	}
}

// When the search after an eviction fails, as for a host that is down, dials
// fail fast with its error and the next search waits for a backoff that doubles
// on each failure and resets on success: one search per backoff, not per dial.
func TestWithProxyless_FailedReSearchBacksOff(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	origNow := now
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = origNow })

	var searches atomic.Int32
	var searchFails, failing atomic.Bool
	errProbe := errors.New("probe failed")
	stubSearch(t, func(string) (transport.StreamDialer, error) {
		searches.Add(1)
		if searchFails.Load() {
			return nil, errProbe
		}
		return switchableDialer{&failing}, nil
	})
	k, err := NewKindling("test", WithProxyless("example.com"))
	if err != nil {
		t.Fatalf("NewKindling() error = %v", err)
	}
	if err := dialSmart(t, k, "example.com:443"); err != nil {
		t.Fatalf("first dial error = %v", err)
	}
	expectSearches := func(want int32, when string) {
		t.Helper()
		if got := searches.Load(); got != want {
			t.Fatalf("searches %s = %d; want %d", when, got, want)
		}
	}

	// The host goes down: every strategy fails, and so does the re-search.
	failing.Store(true)
	searchFails.Store(true)
	for range maxCachedDialFailures {
		_ = dialSmart(t, k, "example.com:443")
	}
	// The third failure evicted; this dial starts the re-search, which fails.
	if err := dialSmart(t, k, "example.com:443"); !errors.Is(err, errProbe) {
		t.Fatalf("dial starting the re-search error = %v; want %v", err, errProbe)
	}
	expectSearches(2, "after the eviction")
	for range 5 {
		if err := dialSmart(t, k, "example.com:443"); !errors.Is(err, errProbe) {
			t.Fatalf("dial during backoff error = %v; want it to fail fast with %v", err, errProbe)
		}
	}
	expectSearches(2, "within the first backoff")

	// The backoff doubles while searches keep failing.
	clock = clock.Add(minSearchBackoff)
	_ = dialSmart(t, k, "example.com:443")
	expectSearches(3, "after the first backoff")
	clock = clock.Add(minSearchBackoff)
	_ = dialSmart(t, k, "example.com:443")
	expectSearches(3, "within the doubled backoff")

	// The host recovers: the next search succeeds and resets the backoff.
	clock = clock.Add(minSearchBackoff)
	searchFails.Store(false)
	failing.Store(false)
	if err := dialSmart(t, k, "example.com:443"); err != nil {
		t.Fatalf("dial after recovery error = %v", err)
	}
	expectSearches(4, "after recovery")
	failing.Store(true)
	searchFails.Store(true)
	for range maxCachedDialFailures {
		_ = dialSmart(t, k, "example.com:443")
	}
	_ = dialSmart(t, k, "example.com:443")
	expectSearches(5, "after a second eviction")
	clock = clock.Add(minSearchBackoff)
	_ = dialSmart(t, k, "example.com:443")
	expectSearches(6, "after a reset backoff")
}
