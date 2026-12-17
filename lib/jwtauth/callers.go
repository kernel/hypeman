package jwtauth

import (
	"context"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"github.com/kernel/hypeman/lib/logger"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Kinds of request a secret-signed token is accepted for.
const (
	KindAPI      = "api"      // an API route
	KindRegistry = "registry" // the registry or /v2/token, with a user token
	KindBuilder  = "builder"  // the registry or /v2/token, with a registry-scoped token
)

// Where a request came from, as seen by this server.
const (
	SourceLoopback = "loopback" // a loopback address
	SourceHost     = "host"     // one of this host's own addresses
	SourceGuest    = "guest"    // the guest network
	SourceRemote   = "remote"   // anywhere else
	SourceUnknown  = "unknown"  // no usable address
)

const (
	// maxSubjectLabels bounds the distinct subject attribute values per process.
	maxSubjectLabels = 16
	maxSubjectLabel  = 64
	maxLoggedSubject = 128

	callerLogInterval = 10 * time.Minute
	maxCallerLogKeys  = 1024

	hostAddrRefresh = time.Minute
	hostAddrRetry   = 5 * time.Second
)

type peerAddrKey struct{}

// ConnContext stores a connection's peer address for Callers. Use it as
// http.Server.ConnContext. Unlike r.RemoteAddr, which middleware may rewrite
// from request headers, the stored address is the TCP peer.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, peerAddrKey{}, c.RemoteAddr())
}

// Callers records who presents tokens signed with this server's secret. By
// default it counts requests by kind and source only. With Details it also
// labels the count with a bounded subject and logs a sampled line per caller
// with the full subject and client address. It never records the token. A nil
// *Callers records nothing.
type Callers struct {
	requests metric.Int64Counter
	sources  *callerSources
	details  bool

	mu       sync.Mutex
	subjects map[string]struct{}
	logged   map[callerLogKey]*callerLogEntry
	// fullUntil is when the earliest entry of a full log table expires; until
	// then a new caller is not logged without scanning the table.
	fullUntil time.Time

	now func() time.Time
}

type callerLogKey struct {
	kind, source, subject string
	hasPermissions        bool
}

type callerLogEntry struct {
	last       time.Time
	suppressed int64
}

// CallersConfig configures NewCallers.
type CallersConfig struct {
	// GuestNetworks are classified as guests.
	GuestNetworks []netip.Prefix
	// Hostnames resolve to addresses classified as the host's own, besides its
	// interface addresses. Name the host's public hostnames so a caller on the
	// host is recognised when its traffic reaches the server through a public
	// address that is translated rather than assigned to an interface.
	Hostnames []string
	// Details adds the subject attribute and the per-caller log line, which
	// disclose token subjects and client addresses.
	Details bool
}

// NewCallers returns a Callers configured by cfg.
func NewCallers(meter metric.Meter, cfg CallersConfig) (*Callers, error) {
	requests, err := meter.Int64Counter("hypeman_secret_token_requests_total",
		metric.WithDescription("Requests authenticated with a token signed with the server's secret, by request kind and caller source, and token subject when caller details are enabled"))
	if err != nil {
		return nil, err
	}
	sources := newCallerSources(cfg.GuestNetworks, cfg.Hostnames)
	if len(cfg.Hostnames) == 0 {
		sources.refresh()
	} else {
		// Publish interface addresses before serving requests, without waiting for DNS.
		next, ok := sources.loadInterfaces()
		sources.host.Store(&hostAddrs{addrs: maps.Clone(next.addrs)})
		sources.refreshing.Store(true)
		go sources.resolve(next, ok)
	}
	return &Callers{
		requests: requests,
		sources:  sources,
		details:  cfg.Details,
		subjects: make(map[string]struct{}),
		logged:   make(map[callerLogKey]*callerLogEntry),
		now:      time.Now,
	}, nil
}

// WithCallers returns a Verifier that records secret-signed tokens with callers.
func (v *Verifier) WithCallers(callers *Callers) *Verifier {
	out := *v
	out.callers = callers
	return &out
}

// SecretSigned reports whether token, as returned by ParseWithClaims, was
// verified with one of the server's secrets rather than as an access token.
func SecretSigned(token *jwt.Token) bool {
	_, ok := token.Method.(*jwt.SigningMethodHMAC)
	return ok
}

// RecordSecretSigned records that r was authenticated, for kind, with a token
// verified with one of the server's secrets. Callers check that with
// SecretSigned or by having rejected access tokens.
func (v *Verifier) RecordSecretSigned(r *http.Request, kind, subject string, hasPermissions bool) {
	if v.callers == nil {
		return
	}
	v.callers.record(r, kind, subject, hasPermissions)
}

func (c *Callers) record(r *http.Request, kind, subject string, hasPermissions bool) {
	ctx := r.Context()
	source, addr := c.sources.classify(r)
	if !c.details {
		c.requests.Add(ctx, 1, metric.WithAttributes(
			attribute.String("kind", kind),
			attribute.String("source", source),
		))
		return
	}

	subject = cleanSubject(subject)
	c.mu.Lock()
	label := c.subjectLabel(subject)
	logIt, suppressed := c.sample(callerLogKey{kind, source, subject, hasPermissions})
	c.mu.Unlock()

	c.requests.Add(ctx, 1, metric.WithAttributes(
		attribute.String("kind", kind),
		attribute.String("source", source),
		attribute.String("subject", label),
	))
	if !logIt {
		return
	}
	clientIP := ""
	if addr.IsValid() {
		clientIP = addr.String()
	}
	logger.FromContext(ctx).InfoContext(ctx, "secret-signed token accepted",
		"kind", kind,
		"source", source,
		"subject", subject,
		"has_permissions", hasPermissions,
		"client_ip", clientIP,
		"method", strings.ToValidUTF8(r.Method, "\uFFFD"),
		"suppressed_since_last", suppressed)
}

// subjectLabel bounds the subject attribute: per-build subjects share one
// value, and only the first maxSubjectLabels other subjects get their own.
// c.mu must be held.
func (c *Callers) subjectLabel(subject string) string {
	switch {
	case subject == "":
		return "none"
	case strings.HasPrefix(subject, "builder-"):
		return "builder-*"
	case len(subject) > maxSubjectLabel || !printableASCII(subject):
		return "other"
	}
	if _, ok := c.subjects[subject]; ok {
		return subject
	}
	if len(c.subjects) >= maxSubjectLabels {
		return "other"
	}
	c.subjects[subject] = struct{}{}
	return subject
}

// sample reports whether to log key now: on first sight, then once per
// callerLogInterval, with how many it skipped since. c.mu must be held.
func (c *Callers) sample(key callerLogKey) (bool, int64) {
	now := c.now()
	if e, ok := c.logged[key]; ok {
		if now.Sub(e.last) < callerLogInterval {
			e.suppressed++
			return false, 0
		}
		suppressed := e.suppressed
		e.last, e.suppressed = now, 0
		return true, suppressed
	}
	if len(c.logged) >= maxCallerLogKeys {
		if now.Before(c.fullUntil) {
			return false, 0
		}
		earliest := time.Time{}
		for k, e := range c.logged {
			if now.Sub(e.last) >= callerLogInterval {
				delete(c.logged, k)
			} else if earliest.IsZero() || e.last.Before(earliest) {
				earliest = e.last
			}
		}
		if len(c.logged) >= maxCallerLogKeys {
			c.fullUntil = earliest.Add(callerLogInterval)
			return false, 0
		}
	}
	c.logged[key] = &callerLogEntry{last: now}
	return true, 0
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// cleanSubject returns subject as valid UTF-8, with invalid bytes replaced,
// cut on a character boundary to at most maxLoggedSubject bytes including
// the "..." that marks a cut.
func cleanSubject(subject string) string {
	subject = strings.ToValidUTF8(subject, "\uFFFD")
	if len(subject) <= maxLoggedSubject {
		return subject
	}
	cut := maxLoggedSubject - len("...")
	for cut > 0 && !utf8.RuneStart(subject[cut]) {
		cut--
	}
	return subject[:cut] + "..."
}

// callerSources classifies a request's caller from its TCP peer.
type callerSources struct {
	guests         []netip.Prefix
	hostnames      []string
	interfaceAddrs func() ([]net.Addr, error)
	lookup         func(ctx context.Context, host string) ([]netip.Addr, error)
	now            func() time.Time

	host       atomic.Pointer[hostAddrs]
	refreshing atomic.Bool
}

type hostAddrs struct {
	addrs      map[netip.Addr]struct{}
	interfaces []netip.Addr
	resolved   map[string][]netip.Addr
	refreshAt  time.Time
}

func newCallerSources(guests []netip.Prefix, hostnames []string) *callerSources {
	s := &callerSources{
		guests:         guests,
		hostnames:      hostnames,
		interfaceAddrs: net.InterfaceAddrs,
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		now: time.Now,
	}
	s.host.Store(&hostAddrs{})
	return s
}

// classify returns where r came from and the address it judged by. A
// connection from loopback is taken to be a local reverse proxy when it
// carries X-Forwarded-For, and the proxy's rightmost entry is the caller.
func (s *callerSources) classify(r *http.Request) (string, netip.Addr) {
	peer, ok := r.Context().Value(peerAddrKey{}).(net.Addr)
	if !ok {
		return SourceUnknown, netip.Addr{}
	}
	tcp, ok := peer.(*net.TCPAddr)
	if !ok {
		return SourceUnknown, netip.Addr{}
	}
	addr := tcp.AddrPort().Addr().Unmap().WithZone("")
	if addr.IsLoopback() {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			last := xff[len(xff)-1]
			if i := strings.LastIndexByte(last, ','); i >= 0 {
				last = last[i+1:]
			}
			forwarded, err := netip.ParseAddr(strings.TrimSpace(last))
			if err != nil {
				return SourceUnknown, netip.Addr{}
			}
			addr = forwarded.Unmap().WithZone("")
		}
	}
	return s.classifyAddr(addr), addr
}

func (s *callerSources) classifyAddr(addr netip.Addr) string {
	switch {
	case !addr.IsValid():
		return SourceUnknown
	case addr.IsLoopback():
		return SourceLoopback
	case s.isHost(addr):
		return SourceHost
	}
	for _, guest := range s.guests {
		if guest.Contains(addr) {
			return SourceGuest
		}
	}
	return SourceRemote
}

// isHost reports whether addr is one of this host's addresses. A miss after
// the refresh deadline reloads the set in the background.
func (s *callerSources) isHost(addr netip.Addr) bool {
	host := s.host.Load()
	if _, ok := host.addrs[addr]; ok {
		return true
	}
	if !s.now().Before(host.refreshAt) && s.refreshing.CompareAndSwap(false, true) {
		// Another refresh may have published since this snapshot was loaded.
		if s.host.Load() != host {
			s.refreshing.Store(false)
		} else {
			go s.refresh()
		}
	}
	return false
}

// refresh loads the interface addresses and the addresses the hostnames
// resolve to. A failed listing or lookup keeps the previous addresses.
func (s *callerSources) refresh() {
	s.resolve(s.loadInterfaces())
}

func (s *callerSources) loadInterfaces() (*hostAddrs, bool) {
	next := &hostAddrs{addrs: make(map[netip.Addr]struct{})}
	ifaceAddrs, err := s.interfaceAddrs()
	if err == nil {
		for _, a := range ifaceAddrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				if addr, ok := netip.AddrFromSlice(ipNet.IP); ok {
					next.interfaces = append(next.interfaces, addr.Unmap())
				}
			}
		}
	} else {
		next.interfaces = s.host.Load().interfaces
	}
	for _, addr := range next.interfaces {
		next.addrs[addr] = struct{}{}
	}
	return next, err == nil
}

func (s *callerSources) resolve(next *hostAddrs, complete bool) {
	defer s.refreshing.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	previous := s.host.Load()
	next.resolved = make(map[string][]netip.Addr, len(s.hostnames))
	for _, hostname := range s.hostnames {
		addrs, err := s.lookup(ctx, hostname)
		if err != nil {
			complete = false
			addrs = previous.resolved[hostname]
		}
		next.resolved[hostname] = addrs
		for _, addr := range addrs {
			next.addrs[addr.Unmap().WithZone("")] = struct{}{}
		}
	}
	interval := hostAddrRefresh
	if !complete {
		interval = hostAddrRetry
	}
	next.refreshAt = s.now().Add(interval)
	s.host.Store(next)
}
