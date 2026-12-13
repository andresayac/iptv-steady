package probe

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPaceTellsTheStartFromTheRest(t *testing.T) {
	began := time.Now()
	meter := pace{window: 4 * time.Second}
	meter.add(1000, began)
	for second := 1; second <= 4; second++ {
		meter.add(100_000, began.Add(time.Duration(second)*time.Second))
	}
	for second := 5; second <= 12; second++ {
		meter.add(400_000, began.Add(time.Duration(second)*time.Second))
	}

	whole, start, later := meter.speeds(began.Add(12 * time.Second))

	if start != 100_000 || later != 400_000 || whole != 3_600_000.0/12 {
		t.Fatalf("speeds = %v, %v, %v; want 300000, 100000 and 400000", whole, start, later)
	}
}

func TestPaceLeavesTheRestUnmeasuredWhenTheReadingStoppedEarly(t *testing.T) {
	began := time.Now()
	meter := pace{window: 4 * time.Second}
	meter.add(1000, began)
	meter.add(2_000_000, began.Add(2*time.Second))

	whole, start, later := meter.speeds(began.Add(2 * time.Second))

	if whole != 1_000_000 || start != 1_000_000 || later != 0 {
		t.Fatalf("speeds = %v, %v, %v; want 1000000, 1000000 and none after the window", whole, start, later)
	}
}

func TestServedByNamesTheServerTheProviderRedirectedTo(t *testing.T) {
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("film")) }))
	defer storage.Close()
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/film.mp4?token=secret", http.StatusFound)
	}))
	defer panel.Close()

	redirected, err := http.Get(panel.URL + "/movie/user/pass/1.mp4")
	if err != nil {
		t.Fatal(err)
	}
	redirected.Body.Close()
	direct, err := http.Get(storage.URL + "/film.mp4")
	if err != nil {
		t.Fatal(err)
	}
	direct.Body.Close()

	if got := servedBy(redirected); got != strings.TrimPrefix(storage.URL, "http://") {
		t.Fatalf("redirected film served by %q, want the storage server's host", got)
	}
	if got := servedBy(direct); got != "panel" {
		t.Fatalf("film sent by the address asked served by %q, want panel", got)
	}
}
