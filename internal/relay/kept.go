package relay

import (
	"fmt"
	"slices"
	"sync"
	"time"
)

// keptFiles holds the movie sessions whose request ended, each waiting file.linger for its player's next request: one
// per viewer, player and title.
type keptFiles struct {
	mu    sync.Mutex
	byKey map[string]*fileSession
}

func keptKey(viewer Viewer, media Media) string {
	return fmt.Sprintf("%s|%s|%s|%d", viewer.User, viewer.Player, media.Kind, media.TitleID)
}

// keep holds a session whose request ended, for the player's next request. A session already kept for the same title is
// closed: the player left it for this one.
func (e *Engine) keep(s *fileSession) {
	e.kept.mu.Lock()
	if e.kept.byKey == nil {
		e.kept.byKey = map[string]*fileSession{}
	}
	replaced := e.kept.byKey[s.key]
	if replaced != nil {
		replaced.idle.Stop()
	}
	e.kept.byKey[s.key] = s
	s.idle = time.AfterFunc(e.file.Linger, func() {
		if e.unkeep(s) {
			s.stop()
		}
	})
	e.kept.mu.Unlock()
	if replaced != nil {
		replaced.close()
	}
}

// unkeep takes a session out of those kept, and reports whether it was still there.
func (e *Engine) unkeep(s *fileSession) bool {
	e.kept.mu.Lock()
	defer e.kept.mu.Unlock()
	if e.kept.byKey[s.key] != s {
		return false
	}
	delete(e.kept.byKey, s.key)
	s.idle.Stop()
	return true
}

// unkeepAll takes out of those kept the sessions playing from an account.
func (e *Engine) unkeepAll(account string) []*fileSession {
	e.kept.mu.Lock()
	defer e.kept.mu.Unlock()
	var taken []*fileSession
	for key, s := range e.kept.byKey {
		if s.servingAccount() == account {
			delete(e.kept.byKey, key)
			s.idle.Stop()
			taken = append(taken, s)
		}
	}
	return taken
}

// Disconnect closes the sessions kept for a user's players, as when the user may no longer play.
func (e *Engine) Disconnect(user string) {
	e.kept.mu.Lock()
	var taken []*fileSession
	for key, s := range e.kept.byKey {
		if s.viewer.User == user {
			delete(e.kept.byKey, key)
			s.idle.Stop()
			taken = append(taken, s)
		}
	}
	e.kept.mu.Unlock()
	for _, s := range taken {
		s.close()
	}
}

// takeKept returns the session kept for the viewer's title when it holds the first byte the request asks for, or the
// byte before it, and plays from an account the request may use. A kept session that does not is closed, so that its
// place is free for the request.
func (e *Engine) takeKept(viewer Viewer, media Media, want byteRange) *fileSession {
	if e.file.Linger <= 0 {
		return nil
	}
	key := keptKey(viewer, media)
	e.kept.mu.Lock()
	s := e.kept.byKey[key]
	if s != nil {
		delete(e.kept.byKey, key)
		s.idle.Stop()
	}
	e.kept.mu.Unlock()
	if s == nil {
		return nil
	}
	allowed := slices.ContainsFunc(media.Sources, func(source Source) bool { return source.Account == s.servingAccount() })
	if offset, known := s.offsetOf(want); allowed && known && s.queue.seek(offset) {
		return s
	}
	s.close()
	return nil
}
