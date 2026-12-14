package settings_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/settings"
)

func seed() *config.Config {
	return &config.Config{
		Users: []config.User{{Username: "viewer", Password: "secret", MaxConnections: 2}},
		Accounts: []config.Account{
			{Name: "one", URL: "https://one.example/", Username: "u1", Password: "p1"},
			{Name: "two", URL: "https://two.example", Username: "u2", Password: "p2"},
		},
		Catalog: config.Catalog{ChannelTags: map[string]string{"two": "T"}},
	}
}

func open(t *testing.T, dir string, cfg *config.Config) *settings.Store {
	t.Helper()
	store, err := settings.Open(dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestTheConfigurationFillsTheStoreOnceAndIsThenNoLongerRead(t *testing.T) {
	dir := t.TempDir()
	store := open(t, dir, seed())
	if unsaved := store.Unsaved(); !slices.Equal(unsaved, []string{settings.UsersFile, settings.AccountsFile}) {
		t.Fatalf("unsaved = %v", unsaved)
	}
	if _, err := os.Stat(filepath.Join(dir, settings.UsersFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("opening wrote %s: %v", settings.UsersFile, err)
	}
	if accounts := store.Accounts(); accounts[0].URL != "https://one.example" || accounts[1].Tag != "T" {
		t.Fatalf("accounts = %+v: the address should lose its slash and the channel tag come along", accounts)
	}

	if err := store.Keep(); err != nil {
		t.Fatal(err)
	}

	for _, file := range []string{settings.UsersFile, settings.AccountsFile} {
		info, err := os.Stat(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("%s has mode %v: it holds passwords", file, info.Mode().Perm())
		}
	}
	other := seed()
	other.Users = []config.User{{Username: "someone-else", Password: "x"}}
	other.Accounts = other.Accounts[:1]
	again := open(t, dir, other)
	if users := again.Users(); len(users) != 1 || users[0].Username != "viewer" {
		t.Fatalf("users = %+v: once saved, the configuration's are no longer read", users)
	}
	if len(again.Accounts()) != 2 || len(again.Unsaved()) != 0 {
		t.Fatalf("accounts = %+v, unsaved %v", again.Accounts(), again.Unsaved())
	}
}

func TestAChangeThatBreaksARuleSavesNothing(t *testing.T) {
	dir := t.TempDir()
	store := open(t, dir, seed())

	err := store.CreateUser(config.User{Username: "new", Password: "pass", Accounts: []string{"gone"}})

	var invalid settings.Invalid
	if !errors.As(err, &invalid) || !strings.Contains(err.Error(), `unknown account "gone"`) {
		t.Fatalf("error = %v", err)
	}
	if len(store.Users()) != 1 {
		t.Fatalf("users = %+v", store.Users())
	}
	if _, err := os.Stat(filepath.Join(dir, settings.UsersFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused change was saved")
	}
	if err := store.CreateUser(config.User{Username: "viewer", Password: "other"}); !errors.Is(err, settings.ErrExists) {
		t.Fatalf("a second user named viewer: %v", err)
	}
	if err := store.CreateUser(config.User{Username: "with space", Password: "pass"}); err == nil {
		t.Fatal("a username a player cannot put in an address was taken")
	}
}

func TestAUsersAccountsAndSectionsKeepTheirUsualOrder(t *testing.T) {
	store := open(t, t.TempDir(), seed())
	expires := time.Date(2027, 1, 1, 5, 0, 0, 123, time.FixedZone("COT", -5*3600))

	err := store.CreateUser(config.User{Username: "family", Password: "pass", Accounts: []string{"two", "one", "two"}, Sections: []string{"live", "vod"}, ExpiresAt: expires, Note: " Mum "})
	if err != nil {
		t.Fatal(err)
	}

	user, _ := store.User("family")
	if !slices.Equal(user.Accounts, []string{"one", "two"}) || !slices.Equal(user.Sections, []string{"vod", "live"}) {
		t.Fatalf("user = %+v", user)
	}
	if !user.ExpiresAt.Equal(expires.Truncate(time.Second)) || user.ExpiresAt.Location() != time.UTC || user.Note != "Mum" {
		t.Fatalf("user = %+v", user)
	}
}

func TestAnAccountKeepsItsPasswordWhenNoneIsGiven(t *testing.T) {
	store := open(t, t.TempDir(), seed())

	before, err := store.UpdateAccount(config.Account{Name: "one", URL: "https://moved.example", Username: "u1"})

	if err != nil {
		t.Fatal(err)
	}
	after, _ := store.Account("one")
	if before.URL != "https://one.example" || after.URL != "https://moved.example" || after.Password != "p1" {
		t.Fatalf("before %+v, after %+v", before, after)
	}
}

func TestDeletingAnAccountTakesItOffItsUsersButNeverLeavesOneWithout(t *testing.T) {
	store := open(t, t.TempDir(), seed())
	for _, user := range []config.User{
		{Username: "both", Password: "pass", Accounts: []string{"one", "two"}},
		{Username: "only", Password: "pass", Accounts: []string{"two"}},
	} {
		if err := store.CreateUser(user); err != nil {
			t.Fatal(err)
		}
	}

	_, err := store.DeleteAccount("two")

	if err == nil || !strings.Contains(err.Error(), `user "only" can use only account "two"`) {
		t.Fatalf("error = %v", err)
	}
	if len(store.Accounts()) != 2 {
		t.Fatal("the account went though a user had no other")
	}
	if _, err := store.UpdateUser(config.User{Username: "only", Password: "pass", Accounts: []string{"one"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteAccount("two"); err != nil {
		t.Fatal(err)
	}
	if both, _ := store.User("both"); !slices.Equal(both.Accounts, []string{"one"}) {
		t.Fatalf("both = %+v", both)
	}
	if names := store.Accounts(); len(names) != 1 || names[0].Name != "one" {
		t.Fatalf("accounts = %+v", names)
	}
}

func TestTheOrderOfAccountsNamesEachOnce(t *testing.T) {
	store := open(t, t.TempDir(), seed())

	for _, wrong := range [][]string{{"one"}, {"one", "one"}, {"one", "three"}} {
		if err := store.OrderAccounts(wrong); err == nil {
			t.Fatalf("order %v was taken", wrong)
		}
	}
	if err := store.OrderAccounts([]string{"two", "one"}); err != nil {
		t.Fatal(err)
	}
	if accounts := store.Accounts(); accounts[0].Name != "two" || accounts[1].Name != "one" {
		t.Fatalf("accounts = %+v", accounts)
	}
}

func TestOnlyTheAccountsInUseAreEnabled(t *testing.T) {
	accounts := seed().Accounts
	accounts[0].Disabled = true
	if enabled := settings.Enabled(accounts); len(enabled) != 1 || enabled[0].Name != "two" || !accounts[0].Disabled {
		t.Fatalf("enabled = %+v", enabled)
	}
}
