package catalog

import (
	"net/url"
	"slices"
	"strings"
	"sync"
)

// Art leads artwork addresses through the proxy, so that pages of other sites may read the images. The zero Art leaves
// them as providers give them.
type Art struct {
	prefix string
}

// ArtAt leads artwork through prefix, an address that ends in a slash: https://host/path?v=1 becomes
// prefix + "https/host/path?v=1".
func ArtAt(prefix string) Art { return Art{prefix: prefix} }

// On reports whether artwork goes through the proxy.
func (a Art) On() bool { return a.prefix != "" }

// URL is the address a player asks for the artwork at address. Anything but an http or https address stays as it is.
func (a Art) URL(address string) string {
	if a.prefix == "" {
		return address
	}
	parsed, host := artAddress(address)
	if parsed == nil {
		return address
	}
	led := a.prefix + parsed.Scheme + "/" + host + parsed.EscapedPath()
	if parsed.Path == "" {
		led += "/"
	}
	if parsed.RawQuery != "" {
		led += "?" + parsed.RawQuery
	}
	return led
}

func (a Art) urls(addresses []string) []string {
	if a.prefix == "" || addresses == nil {
		return addresses
	}
	led := make([]string, len(addresses))
	for i, address := range addresses {
		led[i] = a.URL(address)
	}
	return led
}

// ArtHost is the host, with its port, of an artwork address the proxy may lead, in lower case; empty for any other.
func ArtHost(address string) string {
	_, host := artAddress(address)
	return host
}

func artAddress(address string) (*url.URL, string) {
	scheme, _, found := strings.Cut(address, "://")
	if !found || !strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https") {
		return nil, ""
	}
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Opaque != "" {
		return nil, ""
	}
	return parsed, strings.ToLower(parsed.Host)
}

// ArtAvoided reports whether address is artwork on one of hosts, named without a port.
func ArtAvoided(address string, hosts []string) bool {
	if len(hosts) == 0 {
		return false
	}
	parsed, _ := artAddress(address)
	return parsed != nil && slices.ContainsFunc(hosts, func(host string) bool { return strings.EqualFold(host, parsed.Hostname()) })
}

// avoidedOnly reports whether a list holds artwork and all of it is on one of hosts.
func avoidedOnly(addresses []string, hosts []string) bool {
	return len(addresses) > 0 && !slices.ContainsFunc(addresses, func(address string) bool { return !ArtAvoided(address, hosts) })
}

// artHosts are the hosts of a catalog's artwork, found once.
type artHosts struct {
	once  sync.Once
	hosts map[string]bool
}

// HasArtHost reports whether any title of the catalog has artwork on host: the proxy fetches artwork from those hosts
// only, so it serves nobody as an open relay.
func (c *Catalog) HasArtHost(host string) bool {
	c.art.once.Do(func() {
		c.art.hosts = map[string]bool{}
		for _, section := range c.sections {
			for _, t := range section.Titles {
				c.art.hosts[ArtHost(t.Icon)] = true
				for _, backdrop := range t.Backdrop {
					c.art.hosts[ArtHost(backdrop)] = true
				}
			}
		}
		delete(c.art.hosts, "")
	})
	return c.art.hosts[strings.ToLower(host)]
}
