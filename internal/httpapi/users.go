package httpapi

import (
	"context"
	"crypto/subtle"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"iptv-steady/internal/catalog"
	"iptv-steady/internal/config"
	"iptv-steady/internal/xtream"
)

// expiryCheck is how often the logins that have just ended are looked for, to cut off what they still play.
const expiryCheck = 15 * time.Second

// Why a login that exists may not be used, as players read it in the login's status.
const (
	refusedDisabled = "Disabled"
	refusedExpired  = "Expired"
)

func refusal(user *config.User, now time.Time) string {
	switch {
	case user.Disabled:
		return refusedDisabled
	case user.Expired(now):
		return refusedExpired
	}
	return ""
}

// login finds the user with this username and password, and says why they may not play now when they may not.
func (s *Server) login(username, password string) (*config.User, string) {
	users := s.store.Users()
	var found *config.User
	for i := range users {
		user := &users[i]
		match := subtle.ConstantTimeCompare([]byte(user.Username), []byte(username)) & subtle.ConstantTimeCompare([]byte(user.Password), []byte(password))
		if match == 1 {
			found = user
		}
	}
	if found == nil {
		return nil, ""
	}
	return found, refusal(found, time.Now())
}

// authenticate finds the user who may play now with this username and password.
func (s *Server) authenticate(username, password string) *config.User {
	user, refused := s.login(username, password)
	if refused != "" {
		return nil
	}
	return user
}

// scopeOf is the accounts the user may use.
func scopeOf(user *config.User) catalog.Scope { return catalog.ScopeOf(user.Accounts) }

// sectionFor is a section as the user sees it, nil when they do not see it.
func (s *Server) sectionFor(user *config.User, kind xtream.Kind) *catalog.Section {
	section := s.section(kind)
	if section == nil || !user.Sees(string(kind)) {
		return nil
	}
	return section.View(scopeOf(user))
}

// held is a stream a user plays, which cut ends.
type held struct {
	cancel context.CancelFunc
	cut    atomic.Bool
}

// streams holds what each user plays, so that a user who may no longer play, or no longer as before, is cut off at once.
type streams struct {
	mu     sync.Mutex
	byUser map[string]map[*held]bool
}

func newStreams() *streams { return &streams{byUser: map[string]map[*held]bool{}} }

// hold ties a request to its user. release must follow, when the request ends: it reports whether cut ended it.
func (s *streams) hold(user string, r *http.Request) (*http.Request, func() bool) {
	ctx, cancel := context.WithCancel(r.Context())
	h := &held{cancel: cancel}
	s.mu.Lock()
	if s.byUser[user] == nil {
		s.byUser[user] = map[*held]bool{}
	}
	s.byUser[user][h] = true
	s.mu.Unlock()
	return r.WithContext(ctx), func() bool {
		s.mu.Lock()
		delete(s.byUser[user], h)
		if len(s.byUser[user]) == 0 {
			delete(s.byUser, user)
		}
		s.mu.Unlock()
		cancel()
		return h.cut.Load()
	}
}

// cut ends every stream of a user.
func (s *streams) cut(user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for h := range s.byUser[user] {
		h.cut.Store(true)
		h.cancel()
	}
}

// playing reports whether the user plays anything now.
func (s *streams) playing(user string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byUser[user]) > 0
}

// disconnect cuts off what a user plays and the provider connections kept for their players.
func (s *Server) disconnect(user string) {
	s.streams.cut(user)
	s.engine.Disconnect(user)
}

// watchExpiry cuts off the users whose login has ended while they played.
func (s *Server) watchExpiry(ctx context.Context) {
	ticker := time.NewTicker(expiryCheck)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			for _, user := range s.store.Users() {
				if refusal(&user, now) != "" && s.streams.playing(user.Username) {
					s.disconnect(user.Username)
				}
			}
		}
	}
}
