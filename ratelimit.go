package main

import (
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// clientIP returns the client address taken from X-Forwarded-For, and whether
// the header was present at all. Only that header is used: requests without it
// (e.g. direct local access) are not rate limited.
//
// With a chain like "client, proxy1, proxy2", the entries on the left are
// whatever the client sent and can be forged. The rightmost entry was added
// by the reverse proxy in front of us, so that's the one we trust.
func clientIP(r *http.Request) (ip string, header string, ok bool) {
	vals := r.Header.Values("X-Forwarded-For")
	if len(vals) == 0 {
		return "", "", false
	}
	header = strings.Join(vals, ", ")
	parts := strings.Split(header, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		p := strings.TrimSpace(parts[i])
		if p == "" {
			continue
		}
		if addr, err := netip.ParseAddr(p); err == nil {
			return addr.Unmap().String(), header, true
		}
		if ap, err := netip.ParseAddrPort(p); err == nil { // "1.2.3.4:5678"
			return ap.Addr().Unmap().String(), header, true
		}
		return p, header, true // not an IP, but still a stable key
	}
	return "", header, header != ""
}

// limiter is a sliding-window counter: at most limit events per window per key.
type limiter struct {
	limit  int
	window time.Duration
	now    func() time.Time

	mu     sync.Mutex
	events map[string][]time.Time
}

func newLimiter(limit int, window time.Duration) *limiter {
	return &limiter{limit: limit, window: window, now: time.Now, events: map[string][]time.Time{}}
}

// reserve records an event for key if it's under the limit. It returns the
// event's timestamp (for release) or, when over the limit, how long until the
// oldest event leaves the window.
func (l *limiter) reserve(key string) (at time.Time, retryAfter time.Duration, ok bool) {
	if l == nil || l.limit <= 0 {
		return time.Time{}, 0, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	ev := l.prune(key, now)
	if len(ev) >= l.limit {
		return time.Time{}, ev[0].Add(l.window).Sub(now), false
	}
	l.events[key] = append(ev, now)
	return now, 0, true
}

// release undoes a reserve, for uploads that turn out to be invalid.
func (l *limiter) release(key string, at time.Time) {
	if l == nil || l.limit <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	ev := l.events[key]
	for i, t := range ev {
		if t.Equal(at) {
			l.events[key] = append(ev[:i:i], ev[i+1:]...)
			break
		}
	}
	if len(l.events[key]) == 0 {
		delete(l.events, key)
	}
}

// prune drops expired events for key; the caller holds the lock.
func (l *limiter) prune(key string, now time.Time) []time.Time {
	ev := l.events[key]
	i := 0
	for i < len(ev) && now.Sub(ev[i]) >= l.window {
		i++
	}
	ev = ev[i:]
	if len(ev) == 0 {
		delete(l.events, key)
		return nil
	}
	l.events[key] = ev
	return ev
}

func (l *limiter) gc() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for k := range l.events {
		l.prune(k, now)
	}
}
