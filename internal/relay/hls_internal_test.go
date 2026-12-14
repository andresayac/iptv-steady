package relay

import "testing"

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
