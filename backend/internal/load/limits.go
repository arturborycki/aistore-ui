package load

import (
	"net/http"
	"sync"
	"time"
)

// limiter bounds loads: a process-wide number of slots (like decodeSlots in
// inspect; no queue), one running load per user, and a number of loads per
// user per hour. The counts are per process, not shared between replicas.
type limiter struct {
	slots   chan struct{}
	perHour int

	mu     sync.Mutex
	active map[string]bool
	starts map[string][]time.Time
}

func newLimiter(concurrency, perHour int) *limiter {
	return &limiter{slots: make(chan struct{}, max(concurrency, 1)), perHour: perHour,
		active: map[string]bool{}, starts: map[string][]time.Time{}}
}

// acquire takes a slot for user, or explains why not (429 LoadBusy).
func (l *limiter) acquire(user string, now time.Time) (release func(), err *loadError) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active[user] {
		return nil, newErr(http.StatusTooManyRequests, "LoadBusy", "you already have a load running; wait for it to finish")
	}
	recent := l.starts[user][:0]
	for _, t := range l.starts[user] {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	l.starts[user] = recent
	if l.perHour > 0 && len(recent) >= l.perHour {
		return nil, newErr(http.StatusTooManyRequests, "LoadBusy", "you have started %d loads in the last hour, the most this server allows; try again later", l.perHour)
	}
	select {
	case l.slots <- struct{}{}:
	default:
		return nil, newErr(http.StatusTooManyRequests, "LoadBusy", "the server is busy with other loads; try again in a few minutes")
	}
	l.active[user] = true
	l.starts[user] = append(l.starts[user], now)
	// Forget users without recent loads now and then.
	if len(l.starts) > 1024 {
		for u, ts := range l.starts {
			if len(ts) == 0 || now.Sub(ts[len(ts)-1]) >= time.Hour {
				delete(l.starts, u)
			}
		}
	}
	return func() {
		l.mu.Lock()
		delete(l.active, user)
		l.mu.Unlock()
		<-l.slots
	}, nil
}
