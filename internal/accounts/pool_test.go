package accounts_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/config"
	"iptv-steady/internal/testkit"
)

func account(t *testing.T, places int, lag time.Duration) *accounts.Account {
	t.Helper()
	cfg := testkit.Config(t, testkit.NewPanel(t))
	cfg.Accounts[0].MaxConnections, cfg.Accounts[0].ReleaseLag = places, lag
	return accounts.NewPool(cfg).Get(testkit.AccountName(0))
}

func waited(a *accounts.Account, limit time.Duration) (time.Duration, bool) {
	began := time.Now()
	ready := a.Wait(context.Background(), limit)
	return time.Since(began), ready
}

func TestAClosedConnectionHoldsItsPlaceForTheLag(t *testing.T) {
	a := account(t, 2, 200*time.Millisecond)
	a.Acquire(false)()
	release := a.Acquire(false)

	if !a.Full() {
		t.Fatal("one open and one just closed fill two places")
	}
	took, ready := waited(a, time.Second)
	if !ready || took < 150*time.Millisecond {
		t.Fatalf("waited %s, ready %v; the closed connection frees its place after the lag", took, ready)
	}
	release()
}

func TestOpenConnectionsAreNotWaitedFor(t *testing.T) {
	a := account(t, 1, time.Minute)
	release := a.Acquire(false)
	defer release()

	if took, ready := waited(a, time.Second); !ready || took > 50*time.Millisecond {
		t.Fatalf("waited %s; an open connection ends when its viewer leaves, so waiting for it is pointless", took)
	}
}

func TestTheWaitForAPlaceIsBounded(t *testing.T) {
	a := account(t, 1, time.Minute)
	a.Acquire(false)()

	took, ready := waited(a, 100*time.Millisecond)
	if ready || took < 90*time.Millisecond || took > time.Second {
		t.Fatalf("waited %s, ready %v; want false after the limit", took, ready)
	}
}

func TestWithoutALagAClosedConnectionFreesItsPlaceAtOnce(t *testing.T) {
	a := account(t, 1, 0)
	a.Acquire(false)()

	if a.Full() {
		t.Fatal("without a lag, a closed connection takes no place")
	}
}

func TestABusyAccountIsWaitedForUntilItAskedTo(t *testing.T) {
	a := account(t, 0, 0)
	a.MarkBusy(150 * time.Millisecond)

	if !a.Busy() {
		t.Fatal("the account asked to be left alone")
	}
	took, ready := waited(a, time.Second)
	if !ready || took < 100*time.Millisecond || a.Busy() {
		t.Fatalf("waited %s, ready %v", took, ready)
	}
}

func TestAShorterBusyAnswerNeverShortensALongerOne(t *testing.T) {
	a := account(t, 0, 0)
	a.MarkBusy(time.Minute)
	a.MarkBusy(time.Millisecond)

	time.Sleep(10 * time.Millisecond)
	if !a.Busy() {
		t.Fatal("the longer wait was cut short")
	}
}

func TestWaitsMustNotBeNegative(t *testing.T) {
	cfg := testkit.Config(t, testkit.NewPanel(t))
	cfg.Accounts[0].ReleaseLag = -time.Second
	cfg.Upstream.BusyWait = -time.Second
	err := cfg.Validate()
	if err == nil {
		t.Fatal("negative durations were accepted")
	}
	for _, want := range []string{"release_lag", "busy_wait"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not name %s", err, want)
		}
	}
}

func TestAChannelConnectionHoldsItsPlaceForItsOwnLag(t *testing.T) {
	cfg := testkit.Config(t, testkit.NewPanel(t))
	cfg.Accounts[0].MaxConnections, cfg.Accounts[0].ReleaseLag, cfg.Accounts[0].LiveReleaseLag = 1, time.Minute, 150*time.Millisecond
	a := accounts.NewPool(cfg).Get(testkit.AccountName(0))
	a.Acquire(true)()

	took, ready := waited(a, time.Second)
	if !ready || took < 100*time.Millisecond || took > 500*time.Millisecond {
		t.Fatalf("waited %s, ready %v; a channel frees its place after live_release_lag", took, ready)
	}
	a.Acquire(false)()
	if took, ready := waited(a, 200*time.Millisecond); ready {
		t.Fatalf("waited %s; a file keeps its place for release_lag", took)
	}
}

func TestWithoutALiveLagAChannelUsesTheAccountLag(t *testing.T) {
	a := account(t, 1, time.Minute)
	a.Acquire(true)()

	if !a.Full() {
		t.Fatal("a channel without its own lag keeps its place for release_lag")
	}
}

func TestPlacesFreeInTheOrderTheirLagsEnd(t *testing.T) {
	cfg := testkit.Config(t, testkit.NewPanel(t))
	cfg.Accounts[0].MaxConnections, cfg.Accounts[0].ReleaseLag, cfg.Accounts[0].LiveReleaseLag = 2, time.Minute, 150*time.Millisecond
	a := accounts.NewPool(cfg).Get(testkit.AccountName(0))
	a.Acquire(false)()
	a.Acquire(true)()

	took, ready := waited(a, time.Second)
	if !ready || took > 500*time.Millisecond {
		t.Fatalf("waited %s, ready %v; the channel's place frees first though it closed last", took, ready)
	}
}

func TestAnAccountKeepsItsConnectionsWhenItsSettingsChange(t *testing.T) {
	cfg := testkit.Config(t, testkit.NewPanel(t))
	pool := accounts.NewPool(cfg)
	name := testkit.AccountName(0)
	account := pool.Get(name)
	release := account.Acquire(false)
	defer release()
	client := account.Client()

	changed := cfg.Accounts[0]
	changed.MaxConnections = 1
	pool.Set([]config.Account{changed})

	if pool.Get(name) != account || account.Open() != 1 || !account.Full() {
		t.Fatalf("the account lost its connection or kept its old limit: open %d, full %v", account.Open(), account.Full())
	}
	if account.Client() != client {
		t.Fatal("a new limit should not change the login")
	}
	relogged := changed
	relogged.Password = "another-secret"
	pool.Set([]config.Account{relogged})
	if account.Client() == client || pool.Get(name) != account {
		t.Fatal("a new password should give the account a new client, and keep the account")
	}
	off := relogged
	off.Disabled = true
	pool.Set([]config.Account{off})
	if pool.Get(name) != nil || len(pool.All()) != 0 {
		t.Fatal("an account switched off is still in the pool")
	}
}

func TestAnAccountAddedWhileThePoolRunsIsCheckedAtOnce(t *testing.T) {
	cfg := testkit.Config(t, testkit.NewPanel(t))
	added := cfg.Accounts[0]
	cfg.Accounts = nil
	pool := accounts.NewPool(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		pool.Run(ctx)
		close(stopped)
	}()
	defer func() {
		cancel()
		<-stopped
	}()

	pool.Set([]config.Account{added})

	deadline := time.Now().Add(3 * time.Second)
	for pool.Get(added.Name).Health() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the new account was never checked")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if health := pool.Get(added.Name).Health(); !health.Status.Authorized {
		t.Fatalf("health = %+v", health)
	}
}
