package relay

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAProviderOnTheInternetCannotMakeTheProxyAskForLocalAddresses(t *testing.T) {
	cases := []struct {
		provider, address string
		allowed           bool
	}{
		{"provider.example", "http://cdn.example/seg1.ts", true},
		{"provider.example", "https://203.0.113.7:8080/seg1.ts", true},
		{"provider.example", "http://127.0.0.1:18080/admin", false},
		{"provider.example", "http://localhost/secret", false},
		{"provider.example", "http://10.0.0.5/seg1.ts", false},
		{"provider.example", "http://192.168.1.1/", false},
		{"provider.example", "http://169.254.169.254/latest/meta-data/", false},
		{"provider.example", "http://[::1]:8080/seg1.ts", false},
		{"provider.example", "http://0.0.0.0/seg1.ts", false},
		{"provider.example", "file:///etc/passwd", false},
		{"127.0.0.1", "http://127.0.0.1:9000/seg1.ts", true},
		{"192.168.1.20", "http://192.168.1.20/seg1.ts", true},
	}
	for _, c := range cases {
		if got := mayFetch(c.provider, c.address); got != c.allowed {
			t.Errorf("provider %s, address %s: allowed = %v", c.provider, c.address, got)
		}
	}
}

func TestNamesSealedWithTheKeptKeyOpenAfterARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "hls.key")
	given := part{user: "viewer", account: "main", address: "http://cdn.example/seg1.ts"}
	start := func() *Engine {
		t.Helper()
		e := &Engine{sealer: newSealer(randomSealKey())}
		if err := e.KeepSealKey(path); err != nil {
			t.Fatal(err)
		}
		return e
	}
	name := start().sealer.seal(given)

	if opened, err := start().sealer.open(name); err != nil || opened != given {
		t.Fatalf("after a restart the name opens as %+v, %v", opened, err)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("key file: %v, %v", info, err)
		}
	}
	unkept := &Engine{sealer: newSealer(randomSealKey())}
	if _, err := unkept.sealer.open(name); err == nil {
		t.Fatal("a name opened under another key")
	}

	if err := os.WriteFile(path, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	replaced := start()
	if key, err := os.ReadFile(path); err != nil || len(key) != sealKeySize {
		t.Fatalf("a file holding no key was left as %d bytes, %v", len(key), err)
	}
	if _, err := replaced.sealer.open(name); err == nil {
		t.Fatal("a name given under the replaced key still opened")
	}
}
