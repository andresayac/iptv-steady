// Package settings keeps the users and the accounts that the admin panel manages, in the data directory.
package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"iptv-steady/internal/config"
)

const (
	UsersFile    = "users.json"
	AccountsFile = "accounts.json"
)

var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
)

// Invalid lists what is wrong with a change. Nothing was saved.
type Invalid []string

func (i Invalid) Error() string { return strings.Join(i, "; ") }

// sectionOrder is the order sections are kept in, whatever order they were given in.
var sectionOrder = []string{"vod", "series", "live"}

// Store holds the users and the accounts. Reading never waits: each change saves its file, then replaces the list.
type Store struct {
	dir      string
	mu       sync.Mutex
	users    atomic.Pointer[[]config.User]
	accounts atomic.Pointer[[]config.Account]
	// unsaved names the files whose list still comes from the configuration.
	unsaved []string
}

// Open reads the users and the accounts saved in dir. A list never saved is the configuration's, its accounts tagged
// as catalog.channel_tags says, and Keep saves it.
func Open(dir string, cfg *config.Config) (*Store, error) {
	s := &Store{dir: dir}
	users, err := load[config.User](filepath.Join(dir, UsersFile))
	if errors.Is(err, fs.ErrNotExist) {
		users = slices.Clone(cfg.Users)
		s.unsaved = append(s.unsaved, UsersFile)
	} else if err != nil {
		return nil, err
	}
	accounts, err := load[config.Account](filepath.Join(dir, AccountsFile))
	if errors.Is(err, fs.ErrNotExist) {
		accounts = slices.Clone(cfg.Accounts)
		for i := range accounts {
			if accounts[i].Tag == "" {
				accounts[i].Tag = strings.TrimSpace(cfg.Catalog.ChannelTags[accounts[i].Name])
			}
		}
		s.unsaved = append(s.unsaved, AccountsFile)
	} else if err != nil {
		return nil, err
	}
	for i := range users {
		tidyUser(&users[i], accounts)
	}
	if problems := check(users, accounts); len(problems) > 0 {
		return nil, fmt.Errorf("%s: %w", dir, problems)
	}
	s.users.Store(&users)
	s.accounts.Store(&accounts)
	return s, nil
}

func load[T any](path string) ([]T, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var list []T
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return list, nil
}

// Unsaved names the files whose list still comes from the configuration.
func (s *Store) Unsaved() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.unsaved)
}

// Keep saves the lists that still come from the configuration. From then on the configuration's are not read.
func (s *Store) Keep() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, file := range slices.Clone(s.unsaved) {
		var list any = *s.users.Load()
		if file == AccountsFile {
			list = *s.accounts.Load()
		}
		if err := s.save(file, list); err != nil {
			return err
		}
	}
	return nil
}

// save writes a list whole, so that a crash leaves the old file or the new one, and readable by this user only: it holds
// passwords. The caller holds mu.
func (s *Store) save(file string, list any) error {
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(s.dir, file)
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	s.unsaved = slices.DeleteFunc(s.unsaved, func(name string) bool { return name == file })
	return nil
}

// Users returns the users. The list is shared: never change it.
func (s *Store) Users() []config.User { return *s.users.Load() }

// Accounts returns every account, in order of preference, the disabled ones included. The list is shared: never change it.
func (s *Store) Accounts() []config.Account { return *s.accounts.Load() }

// Enabled returns the accounts in use, in order of preference.
func Enabled(accounts []config.Account) []config.Account {
	return slices.DeleteFunc(slices.Clone(accounts), func(a config.Account) bool { return a.Disabled })
}

// User finds a user by name.
func (s *Store) User(name string) (config.User, bool) {
	users := s.Users()
	if i := slices.IndexFunc(users, func(u config.User) bool { return u.Username == name }); i >= 0 {
		return users[i], true
	}
	return config.User{}, false
}

// Account finds an account by name.
func (s *Store) Account(name string) (config.Account, bool) {
	accounts := s.Accounts()
	if i := slices.IndexFunc(accounts, func(a config.Account) bool { return a.Name == name }); i >= 0 {
		return accounts[i], true
	}
	return config.Account{}, false
}

func names(accounts []config.Account) []string {
	out := make([]string, 0, len(accounts))
	for _, a := range accounts {
		out = append(out, a.Name)
	}
	return out
}

// tidyUser keeps a user's accounts in the order of the accounts and its sections in their usual order, each once.
func tidyUser(u *config.User, accounts []config.Account) {
	if len(u.Accounts) > 0 {
		var ordered []string
		for _, name := range names(accounts) {
			if slices.Contains(u.Accounts, name) {
				ordered = append(ordered, name)
			}
		}
		for _, name := range u.Accounts {
			if !slices.Contains(ordered, name) {
				// Unknown: kept, so that the check reports it.
				ordered = append(ordered, name)
			}
		}
		u.Accounts = slices.Compact(ordered)
	}
	if len(u.Sections) > 0 {
		var ordered []string
		for _, section := range sectionOrder {
			if slices.Contains(u.Sections, section) {
				ordered = append(ordered, section)
			}
		}
		for _, section := range u.Sections {
			if !slices.Contains(ordered, section) {
				ordered = append(ordered, section)
			}
		}
		u.Sections = ordered
	}
	if !u.ExpiresAt.IsZero() {
		u.ExpiresAt = u.ExpiresAt.UTC().Truncate(time.Second)
	}
	u.Note = strings.TrimSpace(u.Note)
}

// check reports what is wrong with the lists as a whole.
func check(users []config.User, accounts []config.Account) Invalid {
	var problems Invalid
	seen := map[string]bool{}
	for i := range accounts {
		a := &accounts[i]
		problems = append(problems, a.Problems()...)
		if seen[a.Name] {
			problems = append(problems, fmt.Sprintf("there is already an account named %q", a.Name))
		}
		seen[a.Name] = true
	}
	known := names(accounts)
	taken := map[string]bool{}
	for i := range users {
		u := &users[i]
		problems = append(problems, u.Problems(known)...)
		if taken[u.Username] {
			problems = append(problems, fmt.Sprintf("there is already a user named %q", u.Username))
		}
		taken[u.Username] = true
	}
	return problems
}

// change applies edit to copies of both lists, checks them, saves those edit reports changed, and only then publishes them.
func (s *Store) change(edit func(users *[]config.User, accounts *[]config.Account) (usersChanged, accountsChanged bool, err error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	users := slices.Clone(*s.users.Load())
	for i := range users {
		users[i].Accounts = slices.Clone(users[i].Accounts)
		users[i].Sections = slices.Clone(users[i].Sections)
	}
	accounts := slices.Clone(*s.accounts.Load())
	usersChanged, accountsChanged, err := edit(&users, &accounts)
	if err != nil {
		return err
	}
	for i := range users {
		tidyUser(&users[i], accounts)
	}
	if problems := check(users, accounts); len(problems) > 0 {
		return problems
	}
	// Users first: if the accounts then fail to save, users name accounts that still exist.
	if usersChanged {
		if err := s.save(UsersFile, users); err != nil {
			return err
		}
		s.users.Store(&users)
	}
	if accountsChanged {
		if err := s.save(AccountsFile, accounts); err != nil {
			return err
		}
		s.accounts.Store(&accounts)
	}
	return nil
}

func indexOfUser(users []config.User, name string) int {
	return slices.IndexFunc(users, func(u config.User) bool { return u.Username == name })
}

func indexOfAccount(accounts []config.Account, name string) int {
	return slices.IndexFunc(accounts, func(a config.Account) bool { return a.Name == name })
}

// CreateUser adds a user.
func (s *Store) CreateUser(u config.User) error {
	return s.change(func(users *[]config.User, _ *[]config.Account) (bool, bool, error) {
		if indexOfUser(*users, u.Username) >= 0 {
			return false, false, fmt.Errorf("user %q: %w", u.Username, ErrExists)
		}
		*users = append(*users, u)
		return true, false, nil
	})
}

// UpdateUser replaces the user of the same name and returns what it was.
func (s *Store) UpdateUser(u config.User) (config.User, error) {
	var before config.User
	err := s.change(func(users *[]config.User, _ *[]config.Account) (bool, bool, error) {
		at := indexOfUser(*users, u.Username)
		if at < 0 {
			return false, false, fmt.Errorf("user %q: %w", u.Username, ErrNotFound)
		}
		before, (*users)[at] = (*users)[at], u
		return true, false, nil
	})
	return before, err
}

// DeleteUser removes a user and returns what it was.
func (s *Store) DeleteUser(name string) (config.User, error) {
	var before config.User
	err := s.change(func(users *[]config.User, _ *[]config.Account) (bool, bool, error) {
		at := indexOfUser(*users, name)
		if at < 0 {
			return false, false, fmt.Errorf("user %q: %w", name, ErrNotFound)
		}
		before = (*users)[at]
		*users = slices.Delete(*users, at, at+1)
		return true, false, nil
	})
	return before, err
}

// CreateAccount adds an account, last in order of preference.
func (s *Store) CreateAccount(a config.Account) error {
	return s.change(func(_ *[]config.User, accounts *[]config.Account) (bool, bool, error) {
		if indexOfAccount(*accounts, a.Name) >= 0 {
			return false, false, fmt.Errorf("account %q: %w", a.Name, ErrExists)
		}
		*accounts = append(*accounts, a)
		return false, true, nil
	})
}

// UpdateAccount replaces the account of the same name, keeping its saved password when a has none, and returns what it was.
func (s *Store) UpdateAccount(a config.Account) (config.Account, error) {
	var before config.Account
	err := s.change(func(_ *[]config.User, accounts *[]config.Account) (bool, bool, error) {
		at := indexOfAccount(*accounts, a.Name)
		if at < 0 {
			return false, false, fmt.Errorf("account %q: %w", a.Name, ErrNotFound)
		}
		before = (*accounts)[at]
		if a.Password == "" {
			a.Password = before.Password
		}
		(*accounts)[at] = a
		return false, true, nil
	})
	return before, err
}

// DeleteAccount removes an account and takes it off the users limited to it. It refuses while a user has no other.
func (s *Store) DeleteAccount(name string) (config.Account, error) {
	var before config.Account
	err := s.change(func(users *[]config.User, accounts *[]config.Account) (bool, bool, error) {
		at := indexOfAccount(*accounts, name)
		if at < 0 {
			return false, false, fmt.Errorf("account %q: %w", name, ErrNotFound)
		}
		var stranded Invalid
		usersChanged := false
		for i := range *users {
			u := &(*users)[i]
			if !slices.Contains(u.Accounts, name) {
				continue
			}
			if len(u.Accounts) == 1 {
				stranded = append(stranded, fmt.Sprintf("user %q can use only account %q: give them another account first", u.Username, name))
				continue
			}
			u.Accounts = slices.DeleteFunc(u.Accounts, func(account string) bool { return account == name })
			usersChanged = true
		}
		if len(stranded) > 0 {
			return false, false, stranded
		}
		before = (*accounts)[at]
		*accounts = slices.Delete(*accounts, at, at+1)
		return usersChanged, true, nil
	})
	return before, err
}

// OrderAccounts sets the order of preference. names must hold every account once.
func (s *Store) OrderAccounts(order []string) error {
	return s.change(func(_ *[]config.User, accounts *[]config.Account) (bool, bool, error) {
		if len(order) != len(*accounts) {
			return false, false, Invalid{"the order must name every account once"}
		}
		ordered := make([]config.Account, 0, len(order))
		for _, name := range order {
			at := indexOfAccount(*accounts, name)
			if at < 0 || indexOfAccount(ordered, name) >= 0 {
				return false, false, Invalid{"the order must name every account once"}
			}
			ordered = append(ordered, (*accounts)[at])
		}
		*accounts = ordered
		return false, true, nil
	})
}
