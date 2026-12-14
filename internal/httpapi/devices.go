package httpapi

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// deviceLinger is how long a device keeps its place after its last stream ends. Players reopen streams all the time: a
// TV every few seconds, a phone for each piece of a film, any player after an error. None of them must lose its place
// to another device in between.
const deviceLinger = 30 * time.Second

// device is what plays a user's streams: a player at an address. Players open several requests for one video, so a
// user's limit counts devices, not requests, and zapping on one device never counts twice.
type device struct {
	address string
	player  string
}

type presence struct {
	open  int
	until time.Time
}

// devices tells how many devices each user plays on, to hold users to their max_connections.
type devices struct {
	now    func() time.Time
	mu     sync.Mutex
	byUser map[string]map[device]*presence
}

func newDevices() *devices {
	return &devices{now: time.Now, byUser: map[string]map[device]*presence{}}
}

// enter admits a stream of a device, unless the user already plays on limit other devices; a limit of 0 or less admits
// every device. leave must follow an admission, when the stream ends.
func (d *devices) enter(user string, limit int, who device) (leave func(), admitted bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	present := d.present(user)
	at, known := present[who]
	if !known {
		if limit > 0 && len(present) >= limit {
			return nil, false
		}
		at = &presence{}
		present[who] = at
	}
	at.open++
	var once sync.Once
	return func() {
		once.Do(func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			at.open--
			at.until = d.now().Add(deviceLinger)
		})
	}, true
}

// count is how many devices the user plays on now.
func (d *devices) count(user string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.present(user))
}

// present returns the user's devices still holding a place, forgetting the others.
func (d *devices) present(user string) map[device]*presence {
	now := d.now()
	present := d.byUser[user]
	if present == nil {
		present = map[device]*presence{}
		d.byUser[user] = present
	}
	for who, at := range present {
		if at.open == 0 && !now.Before(at.until) {
			delete(present, who)
		}
	}
	return present
}

// clientAddress is the viewer's address. A reverse proxy on this machine passes it in X-Real-IP or X-Forwarded-For;
// anyone else could forge those, so they are read only from a proxy on this machine.
func clientAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return host
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
		return real
	}
	// The last address is the one the proxy saw; the ones before it came from the client.
	forwarded := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	if last := strings.TrimSpace(forwarded[len(forwarded)-1]); last != "" {
		return last
	}
	return host
}
