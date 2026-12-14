package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"iptv-steady/internal/catalog"
	"iptv-steady/internal/config"
	"iptv-steady/internal/settings"
	"iptv-steady/internal/xtream"
)

// maxManageBody is the most a change sent from the panel may weigh.
const maxManageBody = 64 << 10

// registerManage serves what the panel changes: users and accounts. Every change must come from the panel's own page.
func (s *Server) registerManage(mux *http.ServeMux) {
	sameOrigin := http.NewCrossOriginProtection()
	change := func(handler http.HandlerFunc) http.HandlerFunc {
		guarded := sameOrigin.Handler(handler)
		return s.adminOnly(func(w http.ResponseWriter, r *http.Request) { guarded.ServeHTTP(w, r) })
	}
	mux.HandleFunc("GET /admin/users.json", s.adminOnly(s.handleUsers))
	mux.HandleFunc("POST /admin/users", change(s.handleCreateUser))
	mux.HandleFunc("PUT /admin/users/{name}", change(s.handleUpdateUser))
	mux.HandleFunc("DELETE /admin/users/{name}", change(s.handleDeleteUser))
	mux.HandleFunc("GET /admin/accounts.json", s.adminOnly(s.handleAccounts))
	mux.HandleFunc("POST /admin/accounts", change(s.handleCreateAccount))
	mux.HandleFunc("PUT /admin/accounts/{name}", change(s.handleUpdateAccount))
	mux.HandleFunc("DELETE /admin/accounts/{name}", change(s.handleDeleteAccount))
	mux.HandleFunc("POST /admin/accounts/{name}/read", change(s.handleReadAccount))
	mux.HandleFunc("PUT /admin/account-order", change(s.handleOrderAccounts))
}

// readChange decodes a change sent as JSON, refusing fields it does not know.
func readChange(w http.ResponseWriter, r *http.Request, into any) bool {
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/json" {
		writeProblem(w, http.StatusUnsupportedMediaType, "changes are sent as application/json")
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxManageBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		writeProblem(w, http.StatusBadRequest, "the change could not be read: "+err.Error())
		return false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		writeProblem(w, http.StatusBadRequest, "the change holds more than one value")
		return false
	}
	return true
}

func writeProblem(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// writeStoreError answers a change the store refused.
func writeStoreError(w http.ResponseWriter, err error) {
	var invalid settings.Invalid
	switch {
	case errors.As(err, &invalid):
		writeProblem(w, http.StatusBadRequest, invalid.Error())
	case errors.Is(err, settings.ErrNotFound):
		writeProblem(w, http.StatusNotFound, err.Error())
	case errors.Is(err, settings.ErrExists):
		writeProblem(w, http.StatusConflict, err.Error())
	default:
		writeProblem(w, http.StatusInternalServerError, "the change could not be saved: "+err.Error())
	}
}

// userView is a user as the panel shows it.
type userView struct {
	config.User
	// Status is active, disabled or expired.
	Status string `json:"status"`
	// Devices is how many devices play on the login now.
	Devices int `json:"devices"`
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	users := s.store.Users()
	out := make([]userView, 0, len(users))
	for _, user := range users {
		status := "active"
		switch refusal(&user, now) {
		case refusedDisabled:
			status = "disabled"
		case refusedExpired:
			status = "expired"
		}
		out = append(out, userView{User: user, Status: status, Devices: s.devices.count(user.Username)})
	}
	writeJSON(w, out)
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var user config.User
	if !readChange(w, r, &user) {
		return
	}
	if err := s.store.CreateUser(user); err != nil {
		writeStoreError(w, err)
		return
	}
	created, _ := s.store.User(user.Username)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(created)
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	var user config.User
	if !readChange(w, r, &user) {
		return
	}
	name := r.PathValue("name")
	if user.Username != name {
		writeProblem(w, http.StatusBadRequest, "a username cannot change: add a new user instead")
		return
	}
	before, err := s.store.UpdateUser(user)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	after, _ := s.store.User(name)
	if mustReconnect(before, after, time.Now()) {
		s.disconnect(name)
	}
	writeJSON(w, after)
}

// mustReconnect reports whether what a user plays must stop after a change: they may no longer play, or no longer what
// they played. Their players then ask again, under the new rules.
func mustReconnect(before, after config.User, now time.Time) bool {
	return refusal(&after, now) != "" || before.Password != after.Password ||
		!slices.Equal(before.Accounts, after.Accounts) || !slices.Equal(before.Sections, after.Sections)
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.store.DeleteUser(name); err != nil {
		writeStoreError(w, err)
		return
	}
	s.disconnect(name)
	w.WriteHeader(http.StatusNoContent)
}

// accountView is an account as the panel shows it. Its password never leaves the server.
type accountView struct {
	Name           string   `json:"name"`
	URL            string   `json:"url"`
	Username       string   `json:"username"`
	MaxConnections int      `json:"max_connections"`
	Sections       []string `json:"sections"`
	// ReleaseLag and LiveReleaseLag are in seconds.
	ReleaseLag     float64 `json:"release_lag"`
	LiveReleaseLag float64 `json:"live_release_lag"`
	Tag            string  `json:"tag"`
	Disabled       bool    `json:"disabled"`
	// Read tells how its catalog was last read; Titles, how many titles of each section it carries in the catalog in use.
	Read   catalog.Read   `json:"read"`
	Titles map[string]int `json:"titles"`
	// Users are those limited to it, among other accounts maybe.
	Users []string `json:"users"`
}

// accountInput is an account as the panel sends it. An empty password keeps the one saved.
type accountInput struct {
	Name           string   `json:"name"`
	URL            string   `json:"url"`
	Username       string   `json:"username"`
	Password       string   `json:"password"`
	MaxConnections int      `json:"max_connections"`
	Sections       []string `json:"sections"`
	ReleaseLag     float64  `json:"release_lag"`
	LiveReleaseLag float64  `json:"live_release_lag"`
	Tag            string   `json:"tag"`
	Disabled       bool     `json:"disabled"`
}

func (in accountInput) account() config.Account {
	seconds := func(value float64) time.Duration {
		return time.Duration(value * float64(time.Second)).Round(time.Millisecond)
	}
	return config.Account{
		Name: strings.TrimSpace(in.Name), URL: strings.TrimSpace(in.URL), Username: strings.TrimSpace(in.Username), Password: in.Password,
		MaxConnections: in.MaxConnections, Sections: in.Sections, ReleaseLag: seconds(in.ReleaseLag), LiveReleaseLag: seconds(in.LiveReleaseLag),
		Tag: strings.TrimSpace(in.Tag), Disabled: in.Disabled,
	}
}

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	reads := s.catalog.Reads()
	current := s.catalog.Current()
	users := s.store.Users()
	accounts := s.store.Accounts()
	out := make([]accountView, 0, len(accounts))
	for _, a := range accounts {
		view := accountView{
			Name: a.Name, URL: a.URL, Username: a.Username, MaxConnections: a.MaxConnections, Sections: a.Sections,
			ReleaseLag: a.ReleaseLag.Seconds(), LiveReleaseLag: a.LiveReleaseLag.Seconds(), Tag: a.Tag, Disabled: a.Disabled,
			Read: reads[a.Name], Titles: map[string]int{}, Users: []string{},
		}
		if view.Sections == nil {
			view.Sections = []string{}
		}
		if current != nil && !a.Disabled {
			for _, kind := range xtream.Kinds {
				if stats := current.Section(kind).Stats.Accounts[a.Name]; stats != nil {
					view.Titles[string(kind)] = stats.Titles
				}
			}
		}
		for _, user := range users {
			if slices.Contains(user.Accounts, a.Name) {
				view.Users = append(view.Users, user.Username)
			}
		}
		out = append(out, view)
	}
	writeJSON(w, out)
}

// applyAccounts puts the saved accounts to work: the pool, the catalog, the details and the guide follow them. fetch
// names the accounts whose catalogs are read from their providers again.
func (s *Server) applyAccounts(fetch ...string) {
	accounts := s.store.Accounts()
	s.pool.Set(accounts)
	s.catalog.Apply(accounts, fetch...)
	s.details.forget()
	s.guides.Renew()
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var in accountInput
	if !readChange(w, r, &in) {
		return
	}
	account := in.account()
	if err := s.store.CreateAccount(account); err != nil {
		writeStoreError(w, err)
		return
	}
	var fetch []string
	if !account.Disabled {
		fetch = []string{account.Name}
	}
	s.applyAccounts(fetch...)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]string{"name": account.Name})
}

func (s *Server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	var in accountInput
	if !readChange(w, r, &in) {
		return
	}
	account := in.account()
	if account.Name != r.PathValue("name") {
		writeProblem(w, http.StatusBadRequest, "an account's name cannot change: add a new account instead")
		return
	}
	before, err := s.store.UpdateAccount(account)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	after, _ := s.store.Account(account.Name)
	var fetch []string
	relogged := before.URL != after.URL || before.Username != after.Username || before.Password != after.Password
	if !after.Disabled && (relogged || before.Disabled) {
		fetch = []string{after.Name}
	}
	s.applyAccounts(fetch...)
	writeJSON(w, map[string]string{"name": after.Name})
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.store.DeleteAccount(name); err != nil {
		writeStoreError(w, err)
		return
	}
	s.applyAccounts()
	s.catalog.Forget(name)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleReadAccount(w http.ResponseWriter, r *http.Request) {
	account, found := s.store.Account(r.PathValue("name"))
	switch {
	case !found:
		writeProblem(w, http.StatusNotFound, "no such account")
		return
	case account.Disabled:
		writeProblem(w, http.StatusConflict, "the account is off: switch it on first")
		return
	}
	s.catalog.Refresh(account.Name)
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleOrderAccounts(w http.ResponseWriter, r *http.Request) {
	var order []string
	if !readChange(w, r, &order) {
		return
	}
	if err := s.store.OrderAccounts(order); err != nil {
		writeStoreError(w, err)
		return
	}
	s.applyAccounts()
	w.WriteHeader(http.StatusNoContent)
}
