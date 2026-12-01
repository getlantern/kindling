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
	"time"

	"golang.getoutline.org/sdk/transport"
)

// smartSearchTimeout bounds one strategy search. The Outline finder applies
// only a per-probe TestTimeout, so without an overall bound a wedged probe set
// pins the search goroutine for the life of the process.
const smartSearchTimeout = 60 * time.Second

// maxCachedDialFailures is how many dials in a row a cached strategy may fail
// before it is forgotten and the next dial searches again. A strategy can stop
// working without the search knowing: one that needs the raw socket (disorder)
// wins while the caller's dialer still returns one, then fails every dial once
// it no longer does, e.g. after a VPN starts routing through a local proxy.
const maxCachedDialFailures = 3

// evictionCooldown is how long a domain keeps its cached strategy, without
// evicting it again, after evicting it led to a search that failed. A host
// that is down fails every strategy, so the search finds nothing better; the
// old strategy goes back in place and dials fail fast, as they did before,
// with one search per cooldown rather than one per dial.
var evictionCooldown = 5 * time.Minute

// now is a seam for tests.
var now = time.Now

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
type smartSearch struct {
	build func() (transport.StreamDialer, error)

	mu       sync.Mutex
	cached   *cachedDialer
	inFlight *pendingSearch
	// evicted is the strategy dialFailed dropped, restored if the search that
	// replaces it fails; noEvictUntil is when it may be dropped again.
	evicted      *cachedDialer
	noEvictUntil time.Time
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

// await returns the domain's dialer, starting a search on first use and joining
// one already under way otherwise. ctx bounds only the wait — the search runs to
// completion on its own goroutine, so work a caller gave up on still serves
// whoever comes next.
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
	if s.inFlight == nil {
		s.inFlight = &pendingSearch{done: make(chan struct{})}
		go s.run(s.inFlight)
	}
	return nil, s.inFlight
}

// run remembers a successful search and deliberately forgets a failed one, so a
// domain blocked at first contact recovers on a later dial without a restart.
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
		case s.evicted != nil:
			s.evicted.failures = 0
			s.cached, pending.cached, pending.err = s.evicted, s.evicted, nil
			s.noEvictUntil = now().Add(evictionCooldown)
		}
		s.evicted = nil
		s.mu.Unlock()
		close(pending.done)
	}()
	dialer, pending.err = s.build()
}

// dialSucceeded clears c's run of failures.
func (s *smartSearch) dialSucceeded(c *cachedDialer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.failures = 0
}

// dialFailed counts a failed dial against c and forgets it, if it is still the
// cached result, once maxCachedDialFailures have failed in a row, unless an
// eviction's failed search put it back less than evictionCooldown ago.
func (s *smartSearch) dialFailed(c *cachedDialer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.failures++
	if c.failures >= maxCachedDialFailures && s.cached == c && !now().Before(s.noEvictUntil) {
		s.evicted, s.cached = c, nil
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
