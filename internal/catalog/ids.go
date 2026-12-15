package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

const firstID int64 = 100000

// IDs keeps the numbers players know stable across syncs, so favorites and resume points survive.
type IDs struct {
	mu sync.Mutex
	// saving keeps saves in order, so that an older copy never replaces a newer one.
	saving sync.Mutex
	path   string
	dirty  bool
	// handed signals that numbers were handed out between syncs, or that saving them failed: nothing else saves them
	// before the next sync.
	handed   chan struct{}
	Next     int64            `json:"next"`
	Keys     map[string]int64 `json:"keys"`
	Aliases  map[int64]int64  `json:"aliases"`
	Episodes map[int64]int64  `json:"episodes"`
}

func LoadIDs(path string) (*IDs, error) {
	ids := &IDs{path: path, handed: make(chan struct{}, 1), Next: firstID, Keys: map[string]int64{}, Aliases: map[int64]int64{}, Episodes: map[int64]int64{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ids, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, ids); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return ids, nil
}

func (s *IDs) Assign(key string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.assignLocked(key)
}

func (s *IDs) assignLocked(key string) int64 {
	if id, found := s.Keys[key]; found {
		return id
	}
	s.Next++
	s.Keys[key] = s.Next
	s.dirty = true
	return s.Next
}

// AssignEpisode numbers an episode when a player opens its series, which happens between syncs.
func (s *IDs) AssignEpisode(series int64, season, episode int) int64 {
	return s.AssignEpisodeOf(series, nil, season, episode)
}

func episodeKey(series int64, season, episode int) string {
	return fmt.Sprintf("episode|%d|%d|%d", series, season, episode)
}

// AssignEpisodeOf numbers an episode of a series that titles merged into, formers. An episode new to the series keeps
// the number it had in the first of them that numbered it, so that players keep where they stopped watching it.
func (s *IDs) AssignEpisodeOf(series int64, formers []int64, season, episode int) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := episodeKey(series, season, episode)
	_, known := s.Keys[key]
	if !known {
		for _, former := range formers {
			if id, found := s.Keys[episodeKey(former, season, episode)]; found {
				s.Keys[key] = id
				s.dirty = true
				break
			}
		}
	}
	id := s.assignLocked(key)
	if s.Episodes[id] != series {
		s.Episodes[id] = series
		s.dirty = true
		known = false
	}
	if !known {
		s.signal()
	}
	return id
}

// Handed signals once numbers were handed out between syncs, or failed to be saved, so that whoever owns the file
// saves them.
func (s *IDs) Handed() <-chan struct{} { return s.handed }

func (s *IDs) EpisodeSeries(id int64) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	series, found := s.Episodes[id]
	return series, found
}

// Resolve follows aliases left behind when titles merged. The bound protects against a corrupted cycle.
func (s *IDs) Resolve(id int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resolveLocked(id)
}

func (s *IDs) resolveLocked(id int64) int64 {
	for range len(s.Aliases) {
		next, found := s.Aliases[id]
		if !found {
			return id
		}
		id = next
	}
	return id
}

// Formers are the numbers of the titles merged into a title, which players may still hold, lowest first.
func (s *IDs) Formers(id int64) []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var formers []int64
	for former := range s.Aliases {
		if s.resolveLocked(former) == id {
			formers = append(formers, former)
		}
	}
	slices.Sort(formers)
	return formers
}

// Lookup returns the number a key holds, without assigning one.
func (s *IDs) Lookup(key string) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, found := s.Keys[key]
	return id, found
}

// GroupID returns the ID for a group of keys. An ID absorbed into another stays as an alias so old favorites still resolve.
func (s *IDs) GroupID(keys []string, used map[int64]bool) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var chosen int64
	for _, key := range keys {
		if id, found := s.Keys[key]; found && !used[id] && (chosen == 0 || id < chosen) {
			chosen = id
		}
	}
	if chosen == 0 {
		s.Next++
		chosen = s.Next
		s.dirty = true
	}
	for _, key := range keys {
		previous, found := s.Keys[key]
		if found && previous == chosen {
			continue
		}
		if found && !used[previous] {
			s.Aliases[previous] = chosen
		}
		s.Keys[key] = chosen
		s.dirty = true
	}
	used[chosen] = true
	return chosen
}

// Save writes the numbers when any changed. Numbers keep being handed out while the file is written.
func (s *IDs) Save() error {
	s.saving.Lock()
	defer s.saving.Unlock()
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	// A copy is quick to take, while encoding a large file would hold up every player asking for a title.
	snapshot := &IDs{Next: s.Next, Keys: maps.Clone(s.Keys), Aliases: maps.Clone(s.Aliases), Episodes: maps.Clone(s.Episodes)}
	s.dirty = false
	s.mu.Unlock()
	raw, err := json.Marshal(snapshot)
	if err == nil {
		err = writeAtomic(s.path, raw)
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		// The numbers still wait to be saved: whoever owns the file tries again.
		s.signal()
		return err
	}
	return nil
}

func (s *IDs) signal() {
	select {
	case s.handed <- struct{}{}:
	default:
	}
}

func writeAtomic(path string, data []byte) error {
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}
