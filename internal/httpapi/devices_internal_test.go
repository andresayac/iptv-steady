package httpapi

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestAUserPlaysOnNoMoreDevicesThanAllowed(t *testing.T) {
	clock := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	d := newDevices()
	d.now = func() time.Time { return clock }
	tv, phone, laptop := device{"203.0.113.7", "tv"}, device{"198.51.100.4", "phone"}, device{"192.0.2.9", "laptop"}

	leaveTV, admitted := d.enter("ana", 2, tv)
	if !admitted {
		t.Fatal("the first device was turned away")
	}
	leavePhone, admitted := d.enter("ana", 2, phone)
	if !admitted {
		t.Fatal("the second device was turned away")
	}
	if _, admitted := d.enter("ana", 2, laptop); admitted {
		t.Fatal("a third device was let in")
	}
	leaveZap, admitted := d.enter("ana", 2, tv)
	if !admitted {
		t.Fatal("a device already playing was turned away when it opened another stream")
	}
	if _, admitted := d.enter("ben", 2, laptop); !admitted {
		t.Fatal("one user's devices took another user's places")
	}

	leaveTV()
	leaveTV()
	leaveZap()
	if _, admitted := d.enter("ana", 2, laptop); admitted {
		t.Fatal("a device lost its place the moment its streams ended")
	}
	clock = clock.Add(deviceLinger)
	leaveLaptop, admitted := d.enter("ana", 2, laptop)
	if !admitted {
		t.Fatal("a device kept its place after it stopped playing")
	}
	if got := d.count("ana"); got != 2 {
		t.Fatalf("devices = %d", got)
	}
	leavePhone()
	leaveLaptop()

	for range 5 {
		if _, admitted := d.enter("carla", 0, device{"192.0.2.1", time.Now().String()}); !admitted {
			t.Fatal("a login without a limit was limited")
		}
	}
}

func TestTheViewersAddressIsTakenFromAProxyOnThisMachineOnly(t *testing.T) {
	cases := []struct {
		remote, realIP, forwarded, want string
	}{
		{"203.0.113.7:51000", "", "", "203.0.113.7"},
		{"203.0.113.7:51000", "10.0.0.1", "10.0.0.2", "203.0.113.7"},
		{"127.0.0.1:51000", "198.51.100.4", "", "198.51.100.4"},
		{"127.0.0.1:51000", "", "10.9.9.9, 198.51.100.4", "198.51.100.4"},
		{"[::1]:51000", "", "", "::1"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/live/a/b/1.ts", nil)
		r.RemoteAddr = c.remote
		if c.realIP != "" {
			r.Header.Set("X-Real-IP", c.realIP)
		}
		if c.forwarded != "" {
			r.Header.Set("X-Forwarded-For", c.forwarded)
		}
		if got := clientAddress(r); got != c.want {
			t.Errorf("from %s with X-Real-IP %q and X-Forwarded-For %q: %s, want %s", c.remote, c.realIP, c.forwarded, got, c.want)
		}
	}
}
