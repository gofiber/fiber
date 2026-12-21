package clientip

import (
	"net"
	"strings"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3/internal/headerlist"
)

// Raw returns the client address that c.IP() reads from a trusted proxy's ProxyHeader without EnableIPValidation.
// header is the ProxyHeader's value, its field lines joined in the order received, and transport is how the peer is
// connected. The address is header as sent (RawValue), which for X-Forwarded-For may be the whole chain, or "" when
// header is empty (NoEntry).
func Raw(header string, transport Transport) Address {
	client := Address{IP: header, Source: RawValue, Peer: transport, UnixSocket: transport == OnUnixSocket}
	if header == "" {
		client.Source = NoEntry
	}
	return client
}

// Walk returns the client address that c.IP() reads from a trusted proxy's ProxyHeader with EnableIPValidation.
// header is the ProxyHeader's value, its field lines joined in the order received; trust says which entries belong to
// trusted proxies; ip and transport are the peer as PeerIP read it.
//
// Walk reads the chain from the right, skips the trusted proxies, and returns the first other entry (ClientEntry).
// When only the Unix socket is trusted there is no proxy address to skip, so the client is the rightmost entry, the
// one the proxy on the socket appended; an entry further left could have been written by the client. An entry that is
// not an IP address, such as IP:port or unknown, names no trusted proxy, so nothing to its left can be trusted. The
// walk stops there and returns the last trusted proxy it passed, or the peer if it passed none (FellBack). A chain made
// only of trusted proxies returns its leftmost entry (LeftmostProxy), and a header with no entry returns the peer
// (NoEntry).
func Walk(header string, trust *Trust, ip net.IP, transport Transport) Address {
	client := Address{Peer: transport, UnixSocket: transport == OnUnixSocket}
	var leftmost string
	for end := len(header); end > 0; {
		entry, prev := headerlist.Prev(header, end)

		// An empty list element is no element (RFC 9110 Section 5.6.1).
		if entry = headerlist.TrimOWS(entry); entry != "" {
			if !isIP(entry) {
				client.IP, client.Source = leftmost, FellBack
				if leftmost == "" {
					client.IP = PeerString(ip, transport)
				}
				return client
			}
			leftmost = entry
			if !trust.trustsEntry(entry) {
				client.IP, client.Source = entry, ClientEntry
				return client
			}
		}
		if prev < 0 {
			break
		}
		end = prev
	}

	if leftmost != "" {
		client.IP, client.Source = leftmost, LeftmostProxy
		return client
	}
	client.IP, client.Source = PeerString(ip, transport), NoEntry
	return client
}

// isIP reports whether entry is an IP address as the walk reads one: IPv4 in its dotted form, or IPv6 without a zone.
func isIP(entry string) bool {
	if strings.IndexByte(entry, ':') >= 0 {
		// A colon makes it IPv6, including the IPv4-mapped form ::ffff:a.b.c.d (RFC 4291 §2.2).
		return utils.IsIPv6(entry)
	}
	return strings.IndexByte(entry, '.') >= 0 && utils.IsIPv4(entry)
}

// trustsEntry reports whether entry, an IP address in the ProxyHeader, is a trusted proxy's.
func (t *Trust) trustsEntry(entry string) bool {
	// utils.ParseIPv4/ParseIPv6 together accept exactly the strings netip.ParseAddr does, without allocating an error
	// for invalid input.
	addr, ok := utils.ParseIPv4(entry)
	if !ok {
		if addr, ok = utils.ParseIPv6(entry); !ok {
			return false
		}
		// An IPv4-mapped address names an IPv4 proxy: look it up as that, as net.IP does for the peer.
		addr = addr.Unmap()
	}
	return t.TrustsAddr(addr)
}
