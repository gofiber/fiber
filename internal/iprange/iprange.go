// Package iprange holds the IP addresses and CIDR prefixes a request's address is
// checked against, for trusted proxies and for the ipfilter middleware. Entries are
// read leniently for trusted proxies, as net.ParseIP and net.ParseCIDR read them,
// and strictly for ipfilter, which refuses an entry that would match addresses other
// than the ones written.
package iprange

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// ipv4MappedBits is the length of the ::ffff:0:0/96 prefix that IPv4-mapped IPv6
// addresses share (RFC 4291 Section 2.5.5.2).
const ipv4MappedBits = 96

// Set is a set of addresses and CIDR prefixes. Its zero value is empty and ready to
// use. A prefix of one address is kept in a map and looked up; a wider one is scanned.
type Set struct {
	addrs    map[netip.Addr]struct{}
	prefixes []netip.Prefix
}

// Add puts prefix in the set, with its host bits cleared. An invalid prefix is ignored.
func (s *Set) Add(prefix netip.Prefix) {
	if !prefix.IsValid() {
		return
	}
	prefix = prefix.Masked()
	if prefix.IsSingleIP() {
		if s.addrs == nil {
			s.addrs = make(map[netip.Addr]struct{})
		}
		s.addrs[prefix.Addr()] = struct{}{}
		return
	}
	s.prefixes = append(s.prefixes, prefix)
}

// Empty reports whether the set holds no address and no prefix.
func (s *Set) Empty() bool {
	return len(s.addrs) == 0 && len(s.prefixes) == 0
}

// Contains reports whether addr is in the set. An IPv4-mapped IPv6 address is read as
// the IPv4 address it carries, and a zoned address matches no entry.
func (s *Set) Contains(addr netip.Addr) bool {
	// Unmap drops the zone of an IPv4-mapped address, so refuse a zone first.
	if addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if len(s.addrs) > 0 {
		if _, ok := s.addrs[addr]; ok {
			return true
		}
	}
	for _, prefix := range s.prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// ParseLenient reads a trusted-proxy entry as net.ParseIP and net.ParseCIDR read it:
// host bits are cleared, a prefix length may carry leading zeros, and an IPv4-mapped
// prefix of /96 or longer covers the IPv4 addresses it maps, as net.IPNet matches it.
// An address is returned as a single-address prefix. The error of a prefix that does
// not parse carries net's own message.
func ParseLenient(entry string) (netip.Prefix, error) {
	if strings.IndexByte(entry, '/') < 0 {
		ip := net.ParseIP(entry)
		if ip == nil {
			return netip.Prefix{}, &net.ParseError{Type: "IP address", Text: entry}
		}
		if ip4 := ip.To4(); ip4 != nil {
			return netip.PrefixFrom(netip.AddrFrom4([4]byte(ip4)), net.IPv4len*8), nil
		}
		return netip.PrefixFrom(netip.AddrFrom16([16]byte(ip)), net.IPv6len*8), nil
	}
	_, network, err := net.ParseCIDR(entry)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%w", err)
	}
	ones, _ := network.Mask.Size()
	if ip4 := network.IP.To4(); ip4 != nil {
		// An IPv4-mapped network keeps its ::ffff marker only at /96 or longer, and
		// net.IPNet then matches IPv4 addresses against the last 32 bits of its mask.
		if len(network.IP) == net.IPv6len {
			ones -= ipv4MappedBits
		}
		return netip.PrefixFrom(netip.AddrFrom4([4]byte(ip4)), ones), nil
	}
	return netip.PrefixFrom(netip.AddrFrom16([16]byte(network.IP)), ones), nil
}

// ParseStrict reads an access-list entry, which must match exactly the addresses it
// names: an address or a CIDR prefix as net/netip parses them, an IPv4-mapped one read
// as the IPv4 address or prefix it carries. It refuses a zoned address, an IPv4-mapped
// prefix shorter than /96, which reaches past the IPv4 addresses, and a prefix with
// host bits set, whose error names the network and the one address it may have meant.
func ParseStrict(entry string) (netip.Prefix, error) {
	if strings.IndexByte(entry, '/') < 0 {
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%q is not an IP address or CIDR prefix: %w", entry, err)
		}
		if addr.Zone() != "" {
			return netip.Prefix{}, fmt.Errorf("%q has a zone, which no client address is matched with", entry)
		}
		addr = addr.Unmap()
		return netip.PrefixFrom(addr, addr.BitLen()), nil
	}
	prefix, err := netip.ParsePrefix(entry)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q is not a CIDR prefix: %w", entry, err)
	}
	if prefix.Addr().Is4In6() {
		if prefix.Bits() < ipv4MappedBits {
			return netip.Prefix{}, fmt.Errorf("%q is an IPv4-mapped prefix shorter than /96, which covers more than IPv4 addresses", entry)
		}
		prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-ipv4MappedBits)
	}
	if masked := prefix.Masked(); masked != prefix {
		return netip.Prefix{}, fmt.Errorf("%q has host bits set: write %s for the network or %s for the one address", entry, masked, prefix.Addr())
	}
	return prefix, nil
}
