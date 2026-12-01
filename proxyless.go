package kindling

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.getoutline.org/sdk/transport"
)

// smartSearchTimeout bounds one strategy search. The Outline finder applies
// only a per-probe TestTimeout, so without an overall bound a wedged probe set
// pins the search goroutine for the life of the process.
const smartSearchTimeout = 60 * time.Second

// maxCachedDialFailures is how many dials in a row a cached strategy may fail
// before a search for a better one starts in the background. A strategy can
// stop working without the search knowing: one that needs the raw socket
// (disorder) wins while the caller's dialer still returns one, then fails
// every dial once it no longer does, e.g. after a VPN starts routing through a
// local proxy.
const maxCachedDialFailures = 3

// Background searches start at least minSearchBackoff apart, so a reachable
// but flaky host can't trigger them back to back. A failed one holds off the
// next for a backoff that starts at minSearchBackoff and doubles to
// maxSearchBackoff. A successful dial or search resets the backoff. The cached
// strategy stays in use throughout, so a host that is down costs one search per
// backoff, and dials work again as soon as the network does.
var (
	minSearchBackoff = 30 * time.Second
	maxSearchBackoff = 5 * time.Minute
)

// now is a seam for tests.
var now = time.Now

// searchHooks is a seam for tests: started runs, under the search's lock, when a
// search starts; finished runs once its result is recorded and published.
type searchHookFuncs struct{ started, finished func(*pendingSearch) }

var searchHooks atomic.Pointer[searchHookFuncs]

// lazySmartDialer dials through one Outline smart dialer per domain, each built
// by a strategy search that starts on first dial rather than at construction.
//
// One search per domain rather than one covering all of them: the search is
// conjunctive, so a single dialer given several domains succeeds only if one
// strategy unblocks every one of them, and a domain that is blocked outright
// then takes the reachable ones down with it.
type lazySmartDialer struct {
	// domains is in caller order, lowercased and deduplicated; domains[0] is the fallback
	// for addresses that match no configured domain.
	domains  []string
	searches map[string]*smartSearch
}

func newLazySmartDialer(
	logWriter io.Writer,
	config []byte,
	stream transport.StreamDialer,
	packet transport.PacketDialer,
	domains []string,
) *lazySmartDialer {
	l := &lazySmartDialer{searches: make(map[string]*smartSearch, len(domains))}
	for _, domain := range domains {
		key := strings.ToLower(domain)
		if _, seen := l.searches[key]; seen {
			continue
		}
		l.domains = append(l.domains, key)
		l.searches[key] = &smartSearch{
			build: func() (transport.StreamDialer, error) {
				ctx, cancel := context.WithTimeout(context.Background(), smartSearchTimeout)
				defer cancel()
				return newSmartDialerFn(ctx, logWriter, config, stream, packet, domain)
			},
		}
	}
	return l
}

// DialStream waits for the search covering addr's host, bounded by ctx, then
// dials through the dialer it produced.
func (l *lazySmartDialer) DialStream(ctx context.Context, addr string) (transport.StreamConn, error) {
	search, matched, err := l.searchFor(addr)
	if err != nil {
		return nil, err
	}
	cached, err := search.await(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := cached.dialer.DialStream(ctx, addr)
	switch {
	case !matched:
		// A host borrowing another domain's strategy says nothing about it:
		// re-searching for that domain can't fix this host.
	case err == nil:
		search.dialSucceeded(cached)
	case ctx.Err() == nil:
		// A dial the caller gave up on says nothing about the strategy.
		search.dialFailed(cached)
	}
	return conn, err
}

// searchFor returns the search for addr's host, falling back to the first
// configured domain: a dialer tuned for a sibling host is a better guess than
// failing the dial outright. matched reports whether the host is configured.
func (l *lazySmartDialer) searchFor(addr string) (search *smartSearch, matched bool, err error) {
	if len(l.domains) == 0 {
		return nil, false, errors.New("no proxyless domains configured")
	}
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	if search, ok := l.searches[strings.ToLower(host)]; ok {
		return search, true, nil
	}
	return l.searches[l.domains[0]], false, nil
}

// smartSearch owns one domain's strategy search. Searches are single-flight:
// callers arriving while one runs join it instead of starting a second.
//
// Once a search succeeds its strategy stays cached; it is only ever replaced,
// by a background search that a run of failed dials starts (refresh).
type smartSearch struct {
	build func() (transport.StreamDialer, error)

	mu       sync.Mutex
	cached   *cachedDialer
	inFlight *pendingSearch
	// backoff and retryAt hold off a refresh after one fails;
	// nextRefresh spaces refreshes regardless of outcome.
	backoff     time.Duration
	retryAt     time.Time
	nextRefresh time.Time
}

// cachedDialer is a search's result. Held by pointer so a dial's outcome is
// credited to the entry it used, not to one a later search put in its place.
type cachedDialer struct {
	dialer   transport.StreamDialer
	failures int // consecutive failed dials, guarded by smartSearch.mu
}

// pendingSearch is one attempt at building a domain's dialer. cached and err
// are written before done is closed, so a caller that has received from done
// may read them without the lock.
type pendingSearch struct {
	done   chan struct{}
	cached *cachedDialer
	err    error
}

// await returns the domain's dialer: the cached one if any, even while a
// refresh runs, and otherwise the result of a search it starts or joins. ctx
// bounds only the wait — the search runs to completion on its own goroutine,
// so work a caller gave up on still serves whoever comes next.
func (s *smartSearch) await(ctx context.Context) (*cachedDialer, error) {
	cached, pending := s.begin()
	if cached != nil {
		return cached, nil
	}
	select {
	case <-pending.done:
		return pending.cached, pending.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// begin hands the search back rather than waiting on it, so the caller that
// starts one can abandon it on its own context just as a joiner can.
func (s *smartSearch) begin() (*cachedDialer, *pendingSearch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cached != nil {
		return s.cached, nil
	}
	return nil, s.startLocked()
}

// startLocked returns the search in flight, starting one if there is none.
func (s *smartSearch) startLocked() *pendingSearch {
	if s.inFlight == nil {
		s.inFlight = &pendingSearch{done: make(chan struct{})}
		if h := searchHooks.Load(); h != nil {
			h.started(s.inFlight)
		}
		go s.run(s.inFlight)
	}
	return s.inFlight
}

// run caches a successful search and deliberately forgets a failed one, so a
// domain blocked at first contact recovers on a later dial without a restart.
// A failed refresh keeps the cached strategy and backs off the next one.
func (s *smartSearch) run(pending *pendingSearch) {
	var dialer transport.StreamDialer
	defer func() {
		if r := recover(); r != nil {
			dialer, pending.err = nil, fmt.Errorf("smart dialer search panicked: %v", r)
		}
		if pending.err == nil && dialer == nil {
			pending.err = errors.New("smart dialer search produced no dialer")
		}
		s.mu.Lock()
		s.inFlight = nil
		switch {
		case pending.err == nil:
			pending.cached = &cachedDialer{dialer: dialer}
			s.cached = pending.cached
			s.backoff, s.retryAt = 0, time.Time{}
		case s.cached != nil:
			s.backoff = min(max(2*s.backoff, minSearchBackoff), maxSearchBackoff)
			s.retryAt = now().Add(s.backoff)
		}
		s.mu.Unlock()
		close(pending.done)
		if h := searchHooks.Load(); h != nil {
			h.finished(pending)
		}
	}()
	dialer, pending.err = s.build()
}

// dialSucceeded clears c's run of failures and, if c is still cached, any
// refresh backoff: the strategy works, so the next run of failures is news.
func (s *smartSearch) dialSucceeded(c *cachedDialer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.failures = 0
	if s.cached == c {
		s.backoff, s.retryAt = 0, time.Time{}
	}
}

// dialFailed counts a failed dial against c and, once maxCachedDialFailures
// have failed in a row on the cached strategy, starts a refresh unless one is
// running, backing off, or started less than minSearchBackoff ago.
func (s *smartSearch) dialFailed(c *cachedDialer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.failures++
	t := now()
	if c.failures >= maxCachedDialFailures && s.cached == c && s.inFlight == nil &&
		!t.Before(s.retryAt) && !t.Before(s.nextRefresh) {
		s.nextRefresh = t.Add(minSearchBackoff)
		s.startLocked()
	}
}

// aliasAddr returns the alias for addr's host, if any, and the address to dial.
func aliasAddr(aliases map[string]string, addr string) (string, string) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", addr
	}
	alias, ok := aliases[strings.ToLower(host)]
	if !ok {
		return "", addr
	}
	return alias, net.JoinHostPort(alias, port)
}

// hostRewriter sends each request to host, which also becomes the TLS server
// name, leaving the caller's request untouched.
type hostRewriter struct {
	host string
	next http.RoundTripper
}

func (h *hostRewriter) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	if _, port, err := net.SplitHostPort(r.URL.Host); err == nil {
		r.URL.Host = net.JoinHostPort(h.host, port)
	} else if strings.Contains(h.host, ":") {
		r.URL.Host = "[" + h.host + "]"
	} else {
		r.URL.Host = h.host
	}
	r.Host = ""
	return h.next.RoundTrip(r)
}

// Close closes next if it can be closed, so the race can release a rewritten
// transport it doesn't use.
func (h *hostRewriter) Close() error {
	if c, ok := h.next.(io.Closer); ok {
		return c.Close()
	}
	return nil
}
