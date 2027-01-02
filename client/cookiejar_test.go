package client

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	neturl "net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"golang.org/x/net/publicsuffix"
)

func cookieKeys(cookies []*fasthttp.Cookie) []string {
	keys := make([]string, 0, len(cookies))
	for _, cookie := range cookies {
		keys = append(keys, string(cookie.Key()))
	}

	return keys
}

// clientTestCJar returns a pooled cookie jar that is released when the test ends.
func clientTestCJar(t *testing.T) *CookieJar {
	t.Helper()
	return clientTestPooled(t, AcquireCookieJar, ReleaseCookieJar)
}

// clientTestCURI returns the URI parsed from rawURL, released when the test ends.
func clientTestCURI(t *testing.T, rawURL string) *fasthttp.URI {
	t.Helper()

	uri := fasthttp.AcquireURI()
	t.Cleanup(func() { fasthttp.ReleaseURI(uri) })
	require.NoError(t, uri.Parse(nil, []byte(rawURL)))

	return uri
}

// clientTestCCookie returns a pooled cookie with the given name and value,
// released when the test ends. The caller adds the attributes it needs.
func clientTestCCookie(t *testing.T, key, value string) *fasthttp.Cookie {
	t.Helper()

	c := fasthttp.AcquireCookie()
	t.Cleanup(func() { fasthttp.ReleaseCookie(c) })
	c.SetKey(key)
	c.SetValue(value)

	return c
}

// clientTestCStored returns a host-only jar entry written at seq for a pooled
// cookie key=v that expires at expire, the zero time for never.
func clientTestCStored(key string, expire time.Time, seq uint64) storedCookie {
	c := fasthttp.AcquireCookie()
	c.SetKey(key)
	c.SetValue("v")
	c.SetExpire(expire)

	return storedCookie{cookie: c, seq: seq, creationSeq: seq, isHostOnly: true}
}

// clientTestCPairs renders cookies as "name=value" and returns them to the pool.
func clientTestCPairs(cookies []*fasthttp.Cookie) []string {
	pairs := make([]string, 0, len(cookies))
	for _, c := range cookies {
		pairs = append(pairs, string(c.Key())+"="+string(c.Value()))
		fasthttp.ReleaseCookie(c)
	}

	return pairs
}

// clientTestCReceive hands jar the Set-Cookie header of a plain-HTTP response to
// a request for host and path.
func clientTestCReceive(jar *CookieJar, host, path, setCookie string) {
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)

	resp.Header.Add("Set-Cookie", setCookie)
	jar.parseCookiesFromResp([]byte(host), []byte(path), false, resp)
}

// clientTestCReceiveURL hands jar the Set-Cookie headers of the response to a
// request for rawURL, whose scheme tells whether the response came over https.
func clientTestCReceiveURL(t *testing.T, jar *CookieJar, rawURL string, setCookies ...string) {
	t.Helper()

	uri := clientTestCURI(t, rawURL)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)

	for _, setCookie := range setCookies {
		resp.Header.Add("Set-Cookie", setCookie)
	}
	jar.parseCookiesFromResp(uri.Host(), uri.Path(), bytes.Equal(uri.Scheme(), httpsScheme), resp)
}

// clientTestCSetByHost parses setCookie, the value of a Set-Cookie header, and
// stores the cookie in jar for example.com with SetByHost.
func clientTestCSetByHost(t *testing.T, jar *CookieJar, setCookie string) {
	t.Helper()

	c := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(c)

	require.NoError(t, c.ParseBytes([]byte(setCookie)))
	jar.SetByHost([]byte("example.com"), c)
}

func Test_CookieJarGet(t *testing.T) {
	t.Parallel()
	cj := &CookieJar{}

	c1 := clientTestCCookie(t, "k", "v")
	c1.SetPath("/make/")

	c2 := clientTestCCookie(t, "kk", "vv")
	c2.SetPath("/make/fasthttp")

	c3 := clientTestCCookie(t, "kkk", "vvv")
	c3.SetPath("/make/fasthttp/great")

	cj.Set(clientTestCURI(t, "http://fasthttp.com/make/"), c1, c2, c3)

	// Each URL gets the cookies whose path is a prefix of its own, and only those.
	for _, tc := range []struct {
		url  string
		want int
	}{
		{url: "http://fasthttp.com/make/", want: 1},
		{url: "http://fasthttp.com/hola", want: 0},
		{url: "http://fasthttp.com/make/fasthttp", want: 2},
		{url: "http://fasthttp.com/make/fasthttp/great", want: 3},
		{url: "http://fasthttp.com/", want: 0},
	} {
		uri := clientTestCURI(t, tc.url)
		cookies := cj.Get(uri)
		require.Len(t, cookies, tc.want, tc.url)
		for _, cookie := range cookies {
			require.True(t, bytes.HasPrefix(uri.Path(), cookie.Path()), tc.url)
		}
	}
}

func Test_CookieJarSetRepeatedCookieKeys(t *testing.T) {
	t.Parallel()
	host := "fast.http"
	cj := &CookieJar{}

	uri := fasthttp.AcquireURI()
	uri.SetHost(host)

	cookie := clientTestCCookie(t, "k", "v")
	cookie2 := clientTestCCookie(t, "k", "v2")
	cookie3 := clientTestCCookie(t, "key", "value")

	cj.Set(uri, cookie, cookie2, cookie3)

	cookies := cj.Get(uri)
	require.Len(t, cookies, 2)
	require.Equal(t, "k", string(cookies[0].Key()))
	require.Equal(t, "v2", string(cookies[0].Value()))
	require.Empty(t, cookies[0].Domain())
	require.True(t, bytes.Equal(cookies[0].Value(), cookie2.Value()))
}

func Test_CookieJarSetKeyValue(t *testing.T) {
	t.Parallel()
	host := "fast.http"
	cj := &CookieJar{}

	uri := fasthttp.AcquireURI()
	uri.SetHost(host)

	cj.SetKeyValue(host, "k", "v")
	cj.SetKeyValue(host, "key", "value")
	cj.SetKeyValue(host, "k", "vv")
	cj.SetKeyValue(host, "key", "value2")
	cj.SetKeyValueBytes(host, []byte("kb"), []byte("vb"))

	cookies := cj.Get(uri)
	require.Len(t, cookies, 3)

	// Verify the entry written via SetKeyValueBytes has the exact key and value.
	var foundBytes bool
	for _, c := range cookies {
		if string(c.Key()) == "kb" {
			foundBytes = true
			require.Equal(t, "vb", string(c.Value()))
		}
	}
	require.True(t, foundBytes, "expected cookie kb=vb written by SetKeyValueBytes")
}

func Test_CookieJarHostStorageIsBounded(t *testing.T) {
	t.Parallel()
	cj := &CookieJar{}

	for i := range maxCookieJarHosts + 32 {
		host := fmt.Sprintf("host-%d.example.com", i)
		cookie := &fasthttp.Cookie{}
		cookie.SetKey("k")
		cookie.SetValue("v")
		cj.SetByHost([]byte(host), cookie)
	}

	require.LessOrEqual(t, len(cj.hostCookies), maxCookieJarHosts)
}

func Test_CookieJarHostEvictionIsDeterministic(t *testing.T) {
	t.Parallel()
	cj := &CookieJar{hostCookies: make(map[string][]storedCookie, maxCookieJarHosts)}
	for i := range maxCookieJarHosts {
		host := fmt.Sprintf("host-%04d.example.com", i+1)
		cj.hostCookies[host] = []storedCookie{clientTestCStored("k", time.Time{}, 0)}
	}

	cj.ensureHostCapacityLocked("zzz.example.com", time.Now())

	_, ok := cj.hostCookies["host-0001.example.com"]
	require.False(t, ok)
	require.Len(t, cj.hostCookies, maxCookieJarHosts-1)
}

func Test_CookieJarHostCapacityPrefersExpiredEntries(t *testing.T) {
	t.Parallel()
	cj := &CookieJar{hostCookies: make(map[string][]storedCookie, maxCookieJarHosts)}
	now := time.Now()

	cj.hostCookies["expired.example.com"] = []storedCookie{clientTestCStored("expired", now.Add(-time.Minute), 0)}
	for i := 1; i < maxCookieJarHosts; i++ {
		cj.hostCookies[fmt.Sprintf("host-%04d.example.com", i)] = []storedCookie{clientTestCStored("k", time.Time{}, 0)}
	}

	cj.ensureHostCapacityLocked("new.example.com", now)

	_, ok := cj.hostCookies["expired.example.com"]
	require.False(t, ok)
	require.Len(t, cj.hostCookies, maxCookieJarHosts-1)
	_, ok = cj.hostCookies["host-0001.example.com"]
	require.True(t, ok)
}

// Test_CookieJarHostCapacityEvictsLeastRecentlyWritten checks that two keys of one response do not
// evict each other on every Set-Cookie line, however their names sort.
func Test_CookieJarHostCapacityEvictsLeastRecentlyWritten(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)
	for i := range maxCookieJarHosts {
		jar.SetKeyValue(fmt.Sprintf("host-%04d.example.com", i), "k", "v")
	}

	for range 8 {
		clientTestCReceive(jar, "0.0.example.org", "/", "a=1")
		clientTestCReceive(jar, "0.0.example.org", "/", "a=1; Domain=0.example.org")
	}

	require.Len(t, jar.hostCookies, maxCookieJarHosts)
	for host, stored := range map[string]bool{
		"0.0.example.org":       true,
		"0.example.org":         true,
		"host-0000.example.com": false,
		"host-0001.example.com": false,
		"host-0002.example.com": true,
	} {
		_, ok := jar.hostCookies[host]
		require.Equal(t, stored, ok, host)
	}
}

func Test_CookieJarHostCapacitySweepsOncePerClockReading(t *testing.T) {
	t.Parallel()
	cj := &CookieJar{hostCookies: make(map[string][]storedCookie, maxCookieJarHosts)}
	now := time.Now()

	for i := range maxCookieJarHosts {
		cj.hostCookies[fmt.Sprintf("host-%04d.example.com", i+1)] = []storedCookie{clientTestCStored("k", time.Time{}, 0)}
	}
	cj.ensureHostCapacityLocked("new-1.example.com", now)

	// The same reading does not sweep again, so the expired entry stays.
	cj.hostCookies["zzz-expired.example.com"] = []storedCookie{clientTestCStored("expired", now.Add(-time.Minute), 0)}
	cj.ensureHostCapacityLocked("new-2.example.com", now)
	_, ok := cj.hostCookies["zzz-expired.example.com"]
	require.True(t, ok)

	// A later reading sweeps again.
	cj.hostCookies["new-2.example.com"] = []storedCookie{clientTestCStored("k", time.Time{}, 0)}
	cj.ensureHostCapacityLocked("new-3.example.com", now.Add(time.Second))
	_, ok = cj.hostCookies["zzz-expired.example.com"]
	require.False(t, ok)
	require.Len(t, cj.hostCookies, maxCookieJarHosts-1)
}

// Test_CookieJarExpiredCookieTakesNoRoom checks that an expired cookie is not stored in a full jar, so it
// evicts no host and leaves the jar no entry that a later key of the same clock reading would evict past.
func Test_CookieJarExpiredCookieTakesNoRoom(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		store  func(t *testing.T, jar *CookieJar)
		stored map[string]bool
		name   string
	}{
		{
			name: "set with a live Domain cookie",
			store: func(t *testing.T, jar *CookieJar) {
				t.Helper()
				expired := clientTestCCookie(t, "a", "1")
				expired.SetExpire(time.Now().Add(-time.Minute))
				live := clientTestCCookie(t, "b", "1")
				live.SetDomain("tenant.example.com")
				jar.Set(clientTestCURI(t, "http://x.tenant.example.com/"), expired, live)
			},
			stored: map[string]bool{"tenant.example.com": true, "x.tenant.example.com": false, "host-0001.example.com": true},
		},
		{
			name: "response",
			store: func(t *testing.T, jar *CookieJar) {
				t.Helper()
				clientTestCReceive(jar, "x.tenant.example.com", "/", "a=1; Max-Age=0")
			},
			stored: map[string]bool{"x.tenant.example.com": false, "host-0000.example.com": true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			for i := range maxCookieJarHosts {
				jar.SetKeyValue(fmt.Sprintf("host-%04d.example.com", i), "k", "v")
			}
			tc.store(t, jar)

			require.Len(t, jar.hostCookies, maxCookieJarHosts)
			for host, stored := range tc.stored {
				_, ok := jar.hostCookies[host]
				require.Equal(t, stored, ok, host)
			}
		})
	}
}

// Test_CookieJarHostSeqFollowsStorageKeys checks that the last-write record of a key is dropped with
// the key, whichever way the key goes.
func Test_CookieJarHostSeqFollowsStorageKeys(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)
	uri := clientTestCURI(t, "http://www.example.com/")

	// A host-only key and a Domain= key, both removed by the server.
	clientTestCReceive(jar, "www.example.com", "/", "a=1")
	clientTestCReceive(jar, "www.example.com", "/", "b=1; Domain=example.com")
	require.Len(t, jar.hostSeq, 2)
	clientTestCReceive(jar, "www.example.com", "/", "a=; Max-Age=0")
	clientTestCReceive(jar, "www.example.com", "/", "b=; Max-Age=0; Domain=example.com")
	require.Empty(t, jar.hostCookies)
	require.Empty(t, jar.hostSeq)

	// A key whose only cookie has expired since it was stored, removed when the jar is read.
	jar.hostCookies["www.example.com"] = []storedCookie{clientTestCStored("c", time.Now().Add(-time.Minute), 1)}
	jar.hostSeq["www.example.com"] = 1
	require.Empty(t, jar.Get(uri))
	require.Empty(t, jar.hostSeq)

	// Keys evicted from a full jar.
	for i := range maxCookieJarHosts + 32 {
		jar.SetKeyValue(fmt.Sprintf("host-%04d.example.com", i), "k", "v")
	}
	require.Len(t, jar.hostCookies, maxCookieJarHosts)
	require.Len(t, jar.hostSeq, maxCookieJarHosts)
}

func Test_CookieJarGetFromResponse(t *testing.T) {
	t.Parallel()
	res := fasthttp.AcquireResponse()
	host := []byte("fast.http")
	uri := fasthttp.AcquireURI()
	uri.SetHostBytes(host)

	res.Header.SetStatusCode(200)
	res.Header.SetCookie(clientTestCCookie(t, "key", "val"))
	res.Header.SetCookie(clientTestCCookie(t, "k", "v"))
	res.Header.SetCookie(clientTestCCookie(t, "kk", "vv"))

	cj := &CookieJar{}
	cj.parseCookiesFromResp(host, nil, false, res)

	cookies := cj.Get(uri)
	require.Len(t, cookies, 3)
	values := map[string]string{"key": "val", "k": "v", "kk": "vv"}
	for _, c := range cookies {
		k := string(c.Key())
		v, ok := values[k]
		require.True(t, ok)
		require.Equal(t, v, string(c.Value()))
		delete(values, k)
	}
	require.Empty(t, values)
}

// Test_CookieJar_ConcurrentInitialization checks that reads and a jar's first
// write synchronize access to the cookie map.
func Test_CookieJar_ConcurrentInitialization(t *testing.T) {
	t.Parallel()
	host := []byte("example.com")
	uri := clientTestCURI(t, "http://example.com/")
	cookie := clientTestCCookie(t, "k", "v")
	for range 100 {
		jar := &CookieJar{}
		start, done := make(chan struct{}), make(chan struct{})
		go func() {
			<-start
			jar.SetByHost(host, cookie)
			close(done)
		}()
		close(start)
		clientTestCPairs(jar.Get(uri))
		<-done
		require.Equal(t, []string{"k=v"}, clientTestCPairs(jar.Get(uri)))
		jar.Release()
	}
}

func Test_CookieJar_HostPort(t *testing.T) {
	t.Parallel()
	jar := &CookieJar{}
	uriSet := clientTestCURI(t, "http://fasthttp.com:80/path")

	jar.Set(uriSet, clientTestCCookie(t, "k", "v"))

	// retrieve using a different port to ensure port is ignored
	uriGet := clientTestCURI(t, "http://fasthttp.com:8080/path")

	cookies := jar.Get(uriGet)
	require.Len(t, cookies, 1)
	require.Equal(t, "k", string(cookies[0].Key()))
	require.Equal(t, "v", string(cookies[0].Value()))
	require.Empty(t, cookies[0].Domain())
}

func Test_CookieJar_isIPLiteral(t *testing.T) {
	t.Parallel()
	// Pinned to net.ParseIP semantics: zoned addresses are rejected.
	tests := []struct {
		host string
		want bool
	}{
		{"192.0.2.1", true},
		{"::1", true},
		{"[::1]", true},
		{"::ffff:192.0.2.1", true},
		{"fe80::1%eth0", false},
		{"[fe80::1%eth0]", false},
		{"example.com", false},
		{"192.0.2.256", false},
		{"", false},
	}
	for _, tt := range tests {
		require.Equal(t, tt.want, isIPLiteral(tt.host), "isIPLiteral(%q)", tt.host)
	}
}

// clientTestCScope is one scenario of the jar's scoping: a cookie with the given
// attributes is stored on behalf of origin, and the jar then has to send it to,
// or withhold it from, the request URLs in sent.
type clientTestCScope struct {
	// expire is the expiry time; zero for a session cookie.
	expire time.Time
	// sent maps a request URL to whether the jar sends the cookie there.
	sent map[string]bool
	// name describes the scenario in the failure output.
	name string
	// origin is the URL of the request the cookie is stored for.
	origin string
	key    string
	value  string
	// domain is the Domain attribute; empty for a host-only cookie.
	domain string
	// path is the Path attribute; empty for none.
	path string
	// hostOnly is the storage key that has to hold exactly one host-only cookie.
	hostOnly string
	// rejected means the jar has to store nothing at all.
	rejected bool
	secure   bool
}

// cookie returns the cookie the scenario stores.
func (s *clientTestCScope) cookie(t *testing.T) *fasthttp.Cookie {
	t.Helper()

	c := clientTestCCookie(t, s.key, s.value)
	if s.domain != "" {
		c.SetDomain(s.domain)
	}
	if s.path != "" {
		c.SetPath(s.path)
	}
	if !s.expire.IsZero() {
		c.SetExpire(s.expire)
	}
	c.SetSecure(s.secure)

	return c
}

// check requires jar to hold and to send the cookie as the scenario says.
func (s *clientTestCScope) check(t *testing.T, jar *CookieJar) {
	t.Helper()

	if s.rejected {
		require.Empty(t, jar.hostCookies)
	}
	if s.hostOnly != "" {
		require.Len(t, jar.hostCookies[s.hostOnly], 1)
		require.True(t, jar.hostCookies[s.hostOnly][0].isHostOnly)
	}
	for target, want := range s.sent {
		got := clientTestCPairs(jar.Get(clientTestCURI(t, target)))
		if want {
			require.Equal(t, []string{s.key + "=" + s.value}, got, "cookies sent to %s", target)
		} else {
			require.Empty(t, got, "cookies sent to %s", target)
		}
	}
}

// Test_CookieJar_ResponseDomainScoping covers the cookies a response sets: which
// Domain attributes the jar honors for the host that answered, and which
// requests it sends the cookie to afterwards.
func Test_CookieJar_ResponseDomainScoping(t *testing.T) {
	t.Parallel()
	for _, tc := range []clientTestCScope{
		{
			name:   "a host-only cookie is not sent to a subdomain",
			origin: "http://example.com/", key: "sid", value: "123",
			sent: map[string]bool{"http://example.com/": true, "http://attacker.example.com/": false},
		},
		{
			name:   "a Domain unrelated to the responding host is rejected",
			origin: "http://attacker.invalid/", key: "sess", value: "evil", domain: "victim.example",
			sent: map[string]bool{"http://victim.example/": false},
		},
		{
			name:   "a public suffix Domain is rejected",
			origin: "http://attacker.com/", key: "sess", value: "evil", domain: "com",
			rejected: true,
		},
		{
			name:   "an exact public suffix Domain is downgraded to host-only",
			origin: "http://com/", key: "sess", value: "ok", domain: "com",
			hostOnly: "com",
			sent:     map[string]bool{"http://com/": true, "http://example.com/": false},
		},
		{
			name:   "a Domain that is a suffix of the responding IP address is rejected",
			origin: "http://1.2.3.4/", key: "sess", value: "evil", domain: "2.3.4",
			rejected: true,
		},
		{
			name:   "an exact IP address Domain is downgraded to host-only",
			origin: "http://127.0.0.1/", key: "sess", value: "ok", domain: "127.0.0.1",
			hostOnly: "127.0.0.1",
			sent:     map[string]bool{"http://127.0.0.1/": true, "http://evil.127.0.0.1/": false},
		},
		{
			name:   "a bracketed IPv6 Domain matching the responding host is downgraded to host-only",
			origin: "http://[::1]/", key: "sess", value: "ok", domain: "[::1]",
			hostOnly: "::1",
			sent:     map[string]bool{"http://[::1]/": true, "http://[0:0:0:0:0:0:0:1]/": true, "http://[::2]/": false},
		},
		{
			name:   "an expanded IPv6 Domain matching the responding host is downgraded to host-only",
			origin: "http://[::1]/", key: "sess", value: "ok", domain: "0:0:0:0:0:0:0:1",
			hostOnly: "::1",
			sent:     map[string]bool{"http://[::1]/": true, "http://[::2]/": false},
		},
		{
			name:   "a mismatched IPv6 Domain is rejected",
			origin: "http://[::1]/", key: "sess", value: "evil", domain: "[::2]",
			rejected: true,
			sent:     map[string]bool{"http://[::1]/": false, "http://[::2]/": false},
		},
		{
			name:   "an IP address Domain from a hostname is rejected",
			origin: "http://evil.127.0.0.1/", key: "sess", value: "evil", domain: "127.0.0.1",
			rejected: true,
			sent:     map[string]bool{"http://127.0.0.1/": false},
		},
		{
			name:   "a Domain cookie is sent to a matching sibling subdomain",
			origin: "http://sub.example.com/", key: "sess", value: "shared", domain: "example.com",
			sent: map[string]bool{"http://other.example.com/": true},
		},
		{
			// execute-api.us-east-1.amazonaws.com is a public suffix, amazonaws.com is not.
			name:   "a Domain above the registrable domain of the responding host is rejected",
			origin: "http://tenant-a.execute-api.us-east-1.amazonaws.com/", key: "sess", value: "tenant",
			domain: "amazonaws.com", rejected: true,
			sent: map[string]bool{
				"http://tenant-b.execute-api.us-east-1.amazonaws.com/": false,
				"http://amazonaws.com/":                                false,
			},
		},
		{
			name:   "a Domain cookie is not sent into another registrable domain below it",
			origin: "http://amazonaws.com/", key: "sess", value: "apex", domain: "amazonaws.com",
			sent: map[string]bool{
				"http://amazonaws.com/":                                true,
				"http://docs.amazonaws.com/":                           true,
				"http://tenant-a.execute-api.us-east-1.amazonaws.com/": false,
			},
		},
		{
			name:   "a Domain cookie is shared inside a registrable domain below a multi-label public suffix",
			origin: "http://a.app.execute-api.us-east-1.amazonaws.com/", key: "sess", value: "shared",
			domain: "app.execute-api.us-east-1.amazonaws.com",
			sent: map[string]bool{
				"http://b.app.execute-api.us-east-1.amazonaws.com/": true,
				"http://other.execute-api.us-east-1.amazonaws.com/": false,
			},
		},
		{
			name:   "a trailing-dot Domain is downgraded to host-only",
			origin: "http://sub.example.com./", key: "sess", value: "123", domain: "example.com.",
			hostOnly: "sub.example.com.",
			sent:     map[string]bool{"http://sub.example.com./": true, "http://other.example.com./": false},
		},
		{
			name:   "a trailing-dot Domain is downgraded to host-only on a plain host",
			origin: "http://sub.example.com/", key: "sess", value: "123", domain: "example.com.",
			hostOnly: "sub.example.com",
			sent:     map[string]bool{"http://sub.example.com/": true, "http://other.example.com/": false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := &CookieJar{}
			resp := clientTestPooled(t, fasthttp.AcquireResponse, fasthttp.ReleaseResponse)
			resp.Header.SetCookie(tc.cookie(t))

			origin := clientTestCURI(t, tc.origin)
			jar.parseCookiesFromResp(origin.Host(), nil, bytes.Equal(origin.Scheme(), httpsScheme), resp)
			tc.check(t, jar)
		})
	}
}

// Test_CookieJar_SetScoping is the same scoping for cookies handed to Set by the
// caller instead of arriving in a response, along with the Path, Secure and
// expiry attributes that further limit where a cookie goes.
func Test_CookieJar_SetScoping(t *testing.T) {
	t.Parallel()
	for _, tc := range []clientTestCScope{
		{
			name:   "a cookie is sent back to the URL it was set for",
			origin: "http://fasthttp.com/hello/world", key: "k", value: "v",
			sent: map[string]bool{"http://fasthttp.com/hello/world": true},
		},
		{
			name:   "an expired cookie is not sent",
			origin: "http://fasthttp.com/make/", key: "k", value: "v", expire: time.Now().Add(-time.Hour),
			sent: map[string]bool{"http://fasthttp.com/make/": false},
		},
		{
			name:   "a Secure cookie is only sent over HTTPS",
			origin: "http://example.com/", key: "k", value: "v", secure: true,
			sent: map[string]bool{"http://example.com/": false, "https://example.com/": true},
		},
		{
			name:   "a Path cookie is sent to the path and below, not to a longer name",
			origin: "http://example.com/api", key: "k", value: "v", path: "/api",
			sent: map[string]bool{
				"http://example.com/api": true, "http://example.com/api/v1": true, "http://example.com/apiv1": false,
			},
		},
		{
			name:   "a host-only cookie is not sent to a subdomain",
			origin: "http://example.com/", key: "sid", value: "123",
			sent: map[string]bool{"http://attacker.example.com/": false},
		},
		{
			name:   "a host-only cookie matches a mixed-case host",
			origin: "http://example.com/", key: "sid", value: "123",
			sent: map[string]bool{"http://Example.com/": true},
		},
		{
			name:   "a Domain unrelated to the origin is rejected",
			origin: "http://attacker.example/", key: "sess", value: "evil", domain: "victim.example",
			sent: map[string]bool{"http://victim.example/": false},
		},
		{
			name:   "an IP address Domain from a hostname is rejected",
			origin: "http://evil.127.0.0.1/", key: "sess", value: "evil", domain: "127.0.0.1",
			rejected: true,
			sent:     map[string]bool{"http://127.0.0.1/": false},
		},
		{
			name:   "a bracketed IPv6 Domain matching the origin is downgraded to host-only",
			origin: "http://[2001:db8:0:0:0:0:0:1]/", key: "sess", value: "ok", domain: "[2001:DB8::1]",
			hostOnly: "2001:db8::1",
			sent:     map[string]bool{"http://[2001:db8::1]/": true, "http://[2001:db8:0:0:0:0:0:1]/": true},
		},
		{
			name:   "a Domain cookie is sent to a sibling subdomain",
			origin: "http://sub.example.com/", key: "k", value: "v", domain: "example.com",
			sent: map[string]bool{"http://other.example.com/": true},
		},
		{
			name:   "a Domain above the registrable domain of the origin is rejected",
			origin: "http://tenant-a.execute-api.us-east-1.amazonaws.com/", key: "sess", value: "tenant",
			domain: "amazonaws.com", rejected: true,
			sent: map[string]bool{"http://tenant-b.execute-api.us-east-1.amazonaws.com/": false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := &CookieJar{}

			jar.Set(clientTestCURI(t, tc.origin), tc.cookie(t))
			tc.check(t, jar)
		})
	}
}

// Test_CookieJar_SetMaxAge covers a cookie the application stores with a Max-Age. fasthttp documents it as taking
// precedence over Expires and, when negative, as deleting the cookie at once; the jar looked at Expires alone, so such
// a cookie was sent for ever.
func Test_CookieJar_SetMaxAge(t *testing.T) {
	t.Parallel()
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)

	for _, tc := range []struct {
		expire time.Time
		name   string
		want   []string
		maxAge int
	}{
		{name: "positive", maxAge: 3600, want: []string{"sid=new"}},
		{name: "positive over a past Expires", maxAge: 3600, expire: past, want: []string{"sid=new"}},
		{name: "beyond a duration", maxAge: math.MaxInt, want: []string{"sid=new"}},
		{name: "negative", maxAge: -1, want: []string{}},
		{name: "negative over a future Expires", maxAge: -1, expire: future, want: []string{}},
		{name: "unset keeps a future Expires", expire: future, want: []string{"sid=new"}},
		{name: "unset keeps a past Expires", expire: past, want: []string{}},
		{name: "unset without Expires", want: []string{"sid=new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			jar.SetKeyValue("example.com", "sid", "old")

			cookie := clientTestCCookie(t, "sid", "new")
			cookie.SetMaxAge(tc.maxAge)
			cookie.SetExpire(tc.expire)
			jar.Set(clientTestCURI(t, "http://example.com/"), cookie)

			require.Equal(t, tc.want, clientTestCPairs(jarGet(t, jar, "http://example.com/")))
			require.Equal(t, tc.maxAge, cookie.MaxAge(), "the jar stores a copy")
		})
	}
}

// Test_CookieJar_MaxAgeBecomesExpiry pins that the jar keeps the date a Max-Age stands for instead of the Max-Age, so
// that storing a cookie Get returned, as an application that saves its jar does, does not start its lifetime over.
func Test_CookieJar_MaxAgeBecomesExpiry(t *testing.T) {
	t.Parallel()
	const url = "http://example.com/"

	for _, tc := range []struct {
		store func(t *testing.T, jar *CookieJar)
		name  string
	}{
		{name: "set", store: func(t *testing.T, jar *CookieJar) {
			t.Helper()
			cookie := clientTestCCookie(t, "sid", "x")
			cookie.SetMaxAge(60)
			jar.Set(clientTestCURI(t, url), cookie)
		}},
		{name: "received", store: func(_ *testing.T, jar *CookieJar) {
			clientTestCReceive(jar, "example.com", "/", "sid=x; Max-Age=60")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			before := time.Now()
			tc.store(t, jar)
			after := time.Now()

			stored := jarGet(t, jar, url)
			require.Len(t, stored, 1)
			require.WithinRange(t, stored[0].Expire(), before.Add(time.Minute), after.Add(time.Minute))
			require.Zero(t, stored[0].MaxAge())

			jar.Set(clientTestCURI(t, url), stored...)
			again := jarGet(t, jar, url)
			require.Len(t, again, 1)
			require.Equal(t, stored[0].Expire(), again[0].Expire())
		})
	}
}

func Test_CookieJar_SetByHostDoesNotMutateHostOnlyCookieToDomainCookie(t *testing.T) {
	t.Parallel()
	jar := &CookieJar{}
	c := clientTestCCookie(t, "sid", "123")

	jar.SetByHost([]byte("example.com"), c)
	require.Empty(t, c.Domain())

	jar.Set(clientTestCURI(t, "http://sub.example.com/"), c)
	require.Empty(t, c.Domain())

	require.Empty(t, jar.Get(clientTestCURI(t, "http://other.example.com/")))
}

// Test_CookieJar_GetSetKeepsHostOnly checks that cookies read with Get keep their scope when they
// are stored again, in another jar or the same one.
func Test_CookieJar_GetSetKeepsHostOnly(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		store func(t *testing.T, jar *CookieJar, cookies []*fasthttp.Cookie)
		name  string
	}{
		{name: "Set", store: func(t *testing.T, jar *CookieJar, cookies []*fasthttp.Cookie) {
			t.Helper()
			jar.Set(clientTestCURI(t, "http://example.com/"), cookies...)
		}},
		{name: "SetByHost", store: func(t *testing.T, jar *CookieJar, cookies []*fasthttp.Cookie) {
			t.Helper()
			jar.SetByHost([]byte("example.com"), cookies...)
		}},
		{name: "Set-Cookie text", store: func(t *testing.T, jar *CookieJar, cookies []*fasthttp.Cookie) {
			t.Helper()
			for _, c := range cookies {
				clientTestCSetByHost(t, jar, string(c.Cookie()))
			}
		}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			origin := clientTestCURI(t, "http://example.com/")
			sub := clientTestCURI(t, "http://sub.example.com/")

			// A host-only cookie, one the jar turned into a host-only cookie,
			// and a domain cookie.
			from := clientTestCJar(t)
			clientTestCReceive(from, "example.com", "/", "sid=1; Path=/")
			clientTestCReceive(from, "example.com", "/", "pinned=2; Path=/; Domain=example.com.")
			clientTestCReceive(from, "example.com", "/", "shared=3; Path=/; Domain=example.com")
			require.Equal(t, []string{"shared=3"}, clientTestCPairs(from.Get(sub)))

			got := from.Get(origin)

			to := clientTestCJar(t)
			testCase.store(t, to, got)
			require.Equal(t, []string{"sid=1", "pinned=2", "shared=3"}, clientTestCPairs(to.Get(origin)))
			require.Equal(t, []string{"shared=3"}, clientTestCPairs(to.Get(sub)))

			testCase.store(t, from, got)
			require.Equal(t, []string{"sid=1", "pinned=2", "shared=3"}, clientTestCPairs(from.Get(origin)))
			require.Equal(t, []string{"shared=3"}, clientTestCPairs(from.Get(sub)))

			require.Len(t, got, 3)
			require.Empty(t, got[0].Domain())
			require.Empty(t, got[1].Domain())
			require.Equal(t, "example.com", string(got[2].Domain()))
			require.Equal(t, []string{"sid=1", "pinned=2", "shared=3"}, clientTestCPairs(got))
		})
	}
}

func Test_CookieJar_MixedHostOnlyAndDomainCookies(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name  string
		order []string
	}{
		{name: "host-only first", order: []string{"host-only", "domain"}},
		{name: "domain first", order: []string{"domain", "host-only"}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			jar := &CookieJar{}

			hostOnlyOrigin := clientTestCURI(t, "http://example.com/")
			domainOrigin := clientTestCURI(t, "http://sub.example.com/")

			hostOnlyCookie := clientTestCCookie(t, "host-only", "123")

			domainCookie := clientTestCCookie(t, "domain", "456")
			domainCookie.SetDomain("example.com")

			for _, cookieType := range testCase.order {
				switch cookieType {
				case "host-only":
					jar.Set(hostOnlyOrigin, hostOnlyCookie)
				case "domain":
					jar.Set(domainOrigin, domainCookie)
				default:
					t.Fatalf("unexpected cookie type %q", cookieType)
				}
			}

			anotherSubdomain := clientTestCURI(t, "http://child.example.com/")
			require.Equal(t, []string{"domain"}, cookieKeys(jar.Get(anotherSubdomain)))

			require.ElementsMatch(t, []string{"domain", "host-only"}, cookieKeys(jar.Get(hostOnlyOrigin)))
		})
	}
}

// Test_CookieJar_SamePathAndPathMatchEdges exercises samePath and pathMatch
// directly. Both treat an empty path as the default "/" (RFC 6265 §5.1.4), and
// pathMatch's prefix rule only extends across a '/' boundary — reachable only
// with inputs the higher-level tests do not produce.
func Test_CookieJar_SamePathAndPathMatchEdges(t *testing.T) {
	t.Parallel()
	t.Run("samePath", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			a, b string
			want bool
		}{
			{"/a", "/a", true},
			{"", "/", true}, // empty defaults to "/"
			{"/", "", true}, // and in the other direction
			{"", "", true},  // both empty
			{"/a", "/b", false},
			{"/a", "/a/b", false}, // exact, not prefix
			{"", "/a", false},
		}
		for _, tc := range testCases {
			require.Equal(t, tc.want, samePath([]byte(tc.a), []byte(tc.b)), "samePath(%q, %q)", tc.a, tc.b)
		}
	})

	t.Run("pathMatch", func(t *testing.T) {
		t.Parallel()
		testCases := []struct {
			reqPath, cookiePath string
			want                bool
		}{
			{"/a", "/a", true},
			{"", "/", true},       // empty request path defaults to "/"
			{"/a", "", true},      // empty cookie path defaults to "/"
			{"/a/b", "/a", true},  // prefix across a '/' boundary
			{"/a/b", "/a/", true}, // cookie path already ends in '/'
			{"/ab", "/a", false},  // prefix but not on a boundary
			{"/b", "/a", false},   // no prefix at all
			{"/a", "/a/b", false}, // request shorter than the cookie path
		}
		for _, tc := range testCases {
			require.Equal(t, tc.want, pathMatch([]byte(tc.reqPath), []byte(tc.cookiePath)),
				"pathMatch(%q, %q)", tc.reqPath, tc.cookiePath)
		}
	})
}

// Test_CookieJar_NilURI pins the nil guards on the exported URI-taking methods:
// they must be no-ops rather than panicking.
func Test_CookieJar_NilURI(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)

	require.Nil(t, jar.Get(nil))

	c := clientTestCCookie(t, "k", "v")
	require.NotPanics(t, func() { jar.Set(nil, c) })
	require.Empty(t, jar.hostCookies, "a nil URI must store nothing")
}

// Test_CookieJar_DomainMatchBoundary pins the RFC 6265 §5.1.3 label-boundary
// semantics of domainMatch: a bare string suffix without a '.' separator must
// never match, and the comparison is ASCII case-insensitive.
func Test_CookieJar_DomainMatchBoundary(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		host, domain string
		want         bool
	}{
		{"example.com", "example.com", true},
		{"sub.example.com", "example.com", true},
		{"deep.sub.example.com", "example.com", true},
		// Suffix overlap without a label boundary must not match.
		{"evilexample.com", "example.com", false},
		{"xample.com", "example.com", false},
		// Domain longer than host never matches.
		{"example.com", "sub.example.com", false},
		{"com", "example.com", false},
		// ASCII case-insensitive on both sides.
		{"EXAMPLE.com", "example.com", true},
		{"sub.EXAMPLE.com", "example.COM", true},
		{"evilEXAMPLE.com", "example.com", false},
		// An IPv6 zone identifier is not a run of DNS labels.
		{"::1%.example.com", "example.com", false},
		{"fe80::1%25.example.com", "example.com", false},
		{"::1%.example.com", "::1%.example.com", true},
		{"::ffff:127.0.0.1%.example.com", "example.com", false},
		// Nor is the tail of an IPv4 address.
		{"192.0.2.1", "2.1", false},
		{"192.0.2.1", "192.0.2.1", true},
	}
	for _, tc := range testCases {
		require.Equal(t, tc.want, domainMatch(tc.host, tc.domain), "domainMatch(%q, %q)", tc.host, tc.domain)
	}
}

// A zone ending in a site's domain must neither receive nor set its cookies.
func Test_CookieJar_IPv6ZoneIsNotASubdomain(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)
	site := clientTestCURI(t, "http://example.com/")
	zoned := clientTestCURI(t, "http://[::1%25.example.com]:8080/")

	c := clientTestCCookie(t, "sess", "secret")
	c.SetDomain("example.com")
	c.SetPath("/")
	jar.Set(site, c)

	require.Empty(t, jar.Get(zoned))

	clientTestCReceive(jar, string(zoned.Host()), string(zoned.Path()), "sess=evil; Domain=example.com; Path=/")

	require.Equal(t, []string{"sess=secret"}, clientTestCPairs(jar.Get(site)))
}

// Test_CookieJar_DistinctPathsCoexist covers RFC 6265 Section 5.3 step 11:
// a stored cookie is only replaced when name, domain and path all match. A
// cookie set for a deeper path must not evict the same-named cookie stored
// for a shallower one.
func Test_CookieJar_DistinctPathsCoexist(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)

	root := clientTestCCookie(t, "a", "root")
	root.SetPath("/")

	admin := clientTestCCookie(t, "a", "admin")
	admin.SetPath("/admin")

	jar.SetByHost([]byte("example.com"), root)
	jar.SetByHost([]byte("example.com"), admin)

	collect := func(path string) map[string]string {
		got := jar.getByHostAndPath([]byte("example.com"), []byte(path), false)
		out := make(map[string]string, len(got))
		for _, c := range got {
			out[string(c.Path())] = string(c.Value())
			fasthttp.ReleaseCookie(c)
		}
		return out
	}

	require.Equal(t, map[string]string{"/": "root"}, collect("/"))
	require.Equal(t, map[string]string{"/": "root", "/admin": "admin"}, collect("/admin"))
	require.Equal(t, map[string]string{"/": "root"}, collect("/other"))

	// Re-setting the same (name, path) replaces in place rather than appending.
	updated := clientTestCCookie(t, "a", "root2")
	updated.SetPath("/")
	jar.SetByHost([]byte("example.com"), updated)

	require.Equal(t, map[string]string{"/": "root2"}, collect("/"))
	require.Equal(t, map[string]string{"/": "root2", "/admin": "admin"}, collect("/admin"))
}

// Test_CookieJar_SetByHost_DoesNotMutateArgument checks the jar's documented
// contract that it only stores copies: normalizing the Domain attribute used
// to case-fold the caller's cookie in place.
func Test_CookieJar_SetByHost_DoesNotMutateArgument(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)

	c := clientTestCCookie(t, "a", "1")
	c.SetDomain("Example.COM")

	jar.SetByHost([]byte("sub.example.com"), c)

	require.Equal(t, "Example.COM", string(c.Domain()))

	// The stored copy is still normalized, so lookups keep working.
	got := jar.getByHostAndPath([]byte("sub.example.com"), []byte("/"), false)
	require.Equal(t, []string{"a=1"}, clientTestCPairs(got))
}

// Test_CookieJar_SetByHost_ReplacesOnNormalizedPath pins SetByHost's documented
// replace semantics against fasthttp's path normalization. SetPathBytes runs the
// value through normalizePath, so a cookie built by ParseBytes can carry a path
// that differs from the one the entry ends up storing. Searching on the raw form
// missed the entry a previous identical call had created and appended a
// duplicate, quietly consuming per-host slots until eviction dropped a
// legitimate cookie.
func Test_CookieJar_SetByHost_ReplacesOnNormalizedPath(t *testing.T) {
	t.Parallel()
	// Each raw path is one fasthttp's normalizePath rewrites: collapsed slashes,
	// a percent escape, a dot segment, and a ';' that gets stripped.
	for _, raw := range []string{"/x//y", "/x/%41", "/x/./y", "/x;y"} {
		t.Run(raw, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)

			const host = "example.com"
			for i := range 3 {
				clientTestCSetByHost(t, jar, fmt.Sprintf("a=v%d; path=%s", i, raw))
			}

			// Three writes of the same name and path must leave one entry.
			require.Len(t, jar.hostCookies[host], 1, "repeated SetByHost calls must replace, not accumulate")

			// And it must be the last value written.
			require.Equal(t, "v2", string(jar.hostCookies[host][0].cookie.Value()))
		})
	}
}

// Test_CookieJar_SetUsesURIDefaultPath pins that Set derives the RFC 6265
// Section 5.1.4 default-path from the URI it is given, the same rule
// parseCookiesFromResp applies to a Set-Cookie received for that URI. A cookie
// with no Path set against "/a/b" is scoped to "/a", not host-wide.
//
// SetByHost has no URI to derive a path from and keeps scoping such cookies to
// "/", so the two entry points stay distinguishable.
func Test_CookieJar_SetUsesURIDefaultPath(t *testing.T) {
	t.Parallel()
	t.Run("Set scopes to the URI default-path", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)

		setURI := clientTestCURI(t, "http://example.com/a/b")

		c := clientTestCCookie(t, "k", "v")

		jar.Set(setURI, c)

		require.Len(t, jar.hostCookies["example.com"], 1)
		require.Equal(t, "/a", string(jar.hostCookies["example.com"][0].cookie.Path()),
			"a path-less cookie must take the URI's default-path")

		// Sent to a sibling under the same directory...
		sibling := clientTestCURI(t, "http://example.com/a/other")
		require.Len(t, clientTestCPairs(jar.Get(sibling)), 1)

		// ...but not host-wide.
		root := clientTestCURI(t, "http://example.com/")
		require.Empty(t, jar.Get(root), "the cookie must not escape its default-path")
	})

	t.Run("an explicit Path still wins", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)

		setURI := clientTestCURI(t, "http://example.com/a/b")

		c := clientTestCCookie(t, "k", "v")
		c.SetPath("/")

		jar.Set(setURI, c)

		require.Equal(t, "/", string(jar.hostCookies["example.com"][0].cookie.Path()))
	})

	t.Run("SetByHost still scopes to root", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)

		c := clientTestCCookie(t, "k", "v")

		jar.SetByHost([]byte("example.com"), c)

		require.Equal(t, "/", string(jar.hostCookies["example.com"][0].cookie.Path()),
			"SetByHost has no request path, so the scope stays at the root")
	})
}

// Test_CookieJar_MatchesStdlibJar cross-checks storage and retrieval against
// net/http/cookiejar, which implements RFC 6265 with the same public-suffix
// list. It caught path-less cookies being stored at "/" instead of the
// request's default-path. That jar has none of the RFC 6265bis rules, so the
// scenarios keep to what both do.
func Test_CookieJar_MatchesStdlibJar(t *testing.T) {
	t.Parallel()
	type setStep struct {
		url    string
		cookie string
	}
	tests := []struct {
		name string
		sets []setStep
		gets []string
	}{
		{
			name: "host only",
			sets: []setStep{{"http://example.com/", "a=1"}},
			gets: []string{"http://example.com/", "http://sub.example.com/", "http://other.com/"},
		},
		{
			name: "domain attribute",
			sets: []setStep{{"http://example.com/", "a=1; Domain=example.com"}},
			gets: []string{"http://example.com/", "http://sub.example.com/"},
		},
		{
			name: "leading dot domain",
			sets: []setStep{{"http://example.com/", "a=1; Domain=.example.com"}},
			gets: []string{"http://example.com/", "http://sub.example.com/"},
		},
		{
			name: "subdomain sets parent",
			sets: []setStep{{"http://sub.example.com/", "a=1; Domain=example.com"}},
			gets: []string{"http://example.com/", "http://sub.example.com/", "http://x.example.com/"},
		},
		{
			name: "public suffix rejected",
			sets: []setStep{{"http://example.com/", "a=1; Domain=com"}},
			gets: []string{"http://example.com/", "http://other.com/"},
		},
		{
			// The host that set it is left out: net/http/cookiejar hands the cookie back to
			// that host alone, and this jar refuses a Domain of another site altogether.
			name: "parent of a multi-label public suffix",
			sets: []setStep{{"http://tenant-a.execute-api.us-east-1.amazonaws.com/", "a=1; Domain=amazonaws.com"}},
			gets: []string{"http://tenant-b.execute-api.us-east-1.amazonaws.com/", "http://amazonaws.com/"},
		},
		{
			name: "domain cookie above a multi-label public suffix",
			sets: []setStep{{"http://amazonaws.com/", "a=1; Domain=amazonaws.com"}},
			gets: []string{
				"http://amazonaws.com/", "http://docs.amazonaws.com/", "http://x.execute-api.us-east-1.amazonaws.com/",
			},
		},
		{
			name: "unrelated domain rejected",
			sets: []setStep{{"http://example.com/", "a=1; Domain=evil.com"}},
			gets: []string{"http://example.com/", "http://evil.com/"},
		},
		{
			name: "explicit paths",
			sets: []setStep{{"http://example.com/", "a=1; Path=/"}, {"http://example.com/admin", "b=2; Path=/admin"}},
			gets: []string{"http://example.com/", "http://example.com/admin", "http://example.com/admin/x", "http://example.com/adminx"},
		},
		{
			name: "secure",
			sets: []setStep{{"https://example.com/", "a=1; Secure"}},
			gets: []string{"https://example.com/", "http://example.com/"},
		},
		{
			name: "overwrite",
			sets: []setStep{{"http://example.com/", "a=1"}, {"http://example.com/", "a=2"}},
			gets: []string{"http://example.com/"},
		},
		{name: "ip host", sets: []setStep{{"http://127.0.0.1/", "a=1"}}, gets: []string{"http://127.0.0.1/"}},
		{
			name: "ip domain",
			sets: []setStep{{"http://127.0.0.1/", "a=1; Domain=127.0.0.1"}},
			gets: []string{"http://127.0.0.1/"},
		},
		{
			name: "default path",
			sets: []setStep{{"http://example.com/a/b", "a=1"}},
			gets: []string{"http://example.com/a/b", "http://example.com/a/", "http://example.com/a", "http://example.com/"},
		},
		{
			name: "default path at root",
			sets: []setStep{{"http://example.com/b", "a=1"}},
			gets: []string{"http://example.com/b", "http://example.com/"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			std, err := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
			require.NoError(t, err)
			jar := clientTestCJar(t)

			for _, s := range tt.sets {
				u, err := neturl.Parse(s.url)
				require.NoError(t, err)

				header := http.Header{}
				header.Add("Set-Cookie", s.cookie)
				std.SetCookies(u, (&http.Response{Header: header}).Cookies())

				clientTestCReceiveURL(t, jar, s.url, s.cookie)
			}

			for _, g := range tt.gets {
				u, err := neturl.Parse(g)
				require.NoError(t, err)

				want := make([]string, 0, 2)
				for _, c := range std.Cookies(u) {
					want = append(want, c.Name+"="+c.Value)
				}
				sort.Strings(want)

				got := clientTestCPairs(jar.Get(clientTestCURI(t, g)))
				sort.Strings(got)

				require.Equal(t, want, got, "request %s", g)
			}
		})
	}
}

// Test_CookieJar_SendsMostSpecificCookie pins RFC 6265 Section 5.4 ordering:
// longer path first, ties broken by creation order.
func Test_CookieJar_SendsMostSpecificCookie(t *testing.T) {
	t.Parallel()
	t.Run("longer path wins", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)

		clientTestCReceive(jar, "example.com", "/admin/login", "sess=ADMINVAL")
		clientTestCReceive(jar, "example.com", "/", "sess=ROOTVAL; Path=/")

		require.Equal(t, "sess=ADMINVAL", cookieHeaderFor(jar, "http://example.com/admin/dashboard"))
		require.Equal(t, "sess=ROOTVAL", cookieHeaderFor(jar, "http://example.com/other"))
	})

	// Equal-length paths stored under *different* keys is the shape where map
	// iteration order decides the winner, so it is the one that needs the
	// explicit tiebreak. Repeat it: Go randomizes map order per run.
	t.Run("equal paths across storage keys are deterministic", func(t *testing.T) {
		t.Parallel()
		for range 50 {
			jar := AcquireCookieJar()

			clientTestCReceive(jar, "sub.example.com", "/ab", "sess=HOSTONLY; Path=/ab")
			clientTestCReceive(jar, "sub.example.com", "/ab", "sess=DOMAINWIDE; Path=/ab; Domain=example.com")

			// Same path length, so the creation-order tiebreak decides: the
			// host-only cookie was stored first and wins every run.
			require.Equal(t, "sess=HOSTONLY", cookieHeaderFor(jar, "http://sub.example.com/ab/c"))

			ReleaseCookieJar(jar)
		}
	})
}

// Test_CookieJar_ReplacingCookieKeepsCreationOrder guards RFC 6265 Section
// 5.3's replacement rule. Replacing a cookie updates its value but preserves
// its creation time, which is used to order equal-length paths in Section 5.4.
func Test_CookieJar_ReplacingCookieKeepsCreationOrder(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)

	clientTestCReceive(jar, "sub.example.com", "/", "sid=DOMAIN; Domain=example.com; Path=/")
	clientTestCReceive(jar, "sub.example.com", "/", "sid=HOST; Path=/")
	clientTestCReceive(jar, "sub.example.com", "/", "sid=DOMAIN-UPDATED; Domain=example.com; Path=/")

	// Both cookies have the same path. The Domain cookie was created first,
	// so its replacement must remain first and be the value sent on the wire.
	require.Equal(t, "sid=DOMAIN-UPDATED", cookieHeaderFor(jar, "http://sub.example.com/"))
}

func Test_CookieJar_ReplacingExpiredCookieIsNew(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		renew func(jar *CookieJar)
		name  string
	}{
		{name: "response", renew: func(jar *CookieJar) {
			clientTestCReceive(jar, "sub.example.com", "/", "sid=DOMAIN-NEW; Domain=example.com; Path=/")
		}},
		{name: "SetByHost", renew: func(jar *CookieJar) {
			c := &fasthttp.Cookie{}
			require.NoError(t, c.Parse("sid=DOMAIN-NEW; Domain=example.com; Path=/"))
			jar.SetByHost([]byte("sub.example.com"), c)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			clientTestCReceive(jar, "sub.example.com", "/", "sid=DOMAIN; Domain=example.com; Path=/")
			clientTestCReceive(jar, "sub.example.com", "/", "sid=HOST; Path=/")
			jar.hostCookies["example.com"][0].cookie.SetExpire(time.Now().Add(-time.Minute))

			tc.renew(jar)

			require.Equal(t, "sid=HOST", cookieHeaderFor(jar, "http://sub.example.com/"))
		})
	}
}

// cookieHeaderFor renders the Cookie header the jar would put on a request.
func cookieHeaderFor(jar *CookieJar, rawURL string) string {
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	req.SetRequestURI(rawURL)
	jar.dumpCookiesToReq(req)
	return string(req.Header.Peek("Cookie"))
}

// Test_CookieJar_DefaultPathStaysReachable guards the default-path against
// fasthttp's Cookie.SetPathBytes, which percent-decodes the value it is given.
// The path already came out of URI.Path() decoded once, so a naive set decoded
// it twice and stored a scope the setting URL itself could never match.
//
// The invariant is reachability, not exact scope: a path containing ';' cannot
// round-trip at all (SetPathBytes rewrites it unconditionally), so those fall
// back to "/" — the same scope every path-less cookie had before default-path
// scoping existed. Broader than the RFC prescribes, but never silently lost.
func Test_CookieJar_DefaultPathStaysReachable(t *testing.T) {
	t.Parallel()
	for _, rawURL := range []string{
		"http://example.com/a%2541b/c",
		"http://example.com/plain/c",
		"http://example.com/matrix;v=1/c",
	} {
		t.Run(rawURL, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)

			uri := clientTestCURI(t, rawURL)
			clientTestCReceive(jar, string(uri.Host()), string(uri.Path()), "k=v")

			got := clientTestCPairs(jar.Get(uri))
			require.Equal(t, []string{"k=v"}, got, "cookie must still be sent to the URL that set it")
		})
	}
}

// Test_CookieJar_PathAttributeWithEscapes covers a Path attribute that holds a percent-escape. A request
// path matches a cookie path as the two were sent (RFC 6265 Sections 5.1.4 and 5.4), and the jar compared
// the attribute as the server wrote it with the request path as fasthttp reads it, decoded: a cookie set
// with Path=/caf%C3%A9 was never sent back, and one set with Path=/my%20app went to "/my%2520app" alone.
func Test_CookieJar_PathAttributeWithEscapes(t *testing.T) {
	t.Parallel()
	const site = "http://example.com"
	for _, tc := range []struct {
		name string
		path string   // the Path attribute
		sent []string // request paths that get the cookie
		not  []string // request paths that do not
	}{
		{
			name: "non-ASCII", path: "/caf%C3%A9",
			sent: []string{"/caf%C3%A9", "/caf%C3%A9/menu", "/caf%c3%a9/menu"},
			not:  []string{"/", "/cafe/menu", "/caf%C3%A9s"},
		},
		{name: "lower-case hex", path: "/caf%c3%a9", sent: []string{"/caf%C3%A9/menu"}, not: []string{"/"}},
		{name: "space", path: "/my%20app", sent: []string{"/my%20app/home"}, not: []string{"/my%2520app/home", "/my"}},
		{name: "percent sign", path: "/100%25", sent: []string{"/100%25/off"}, not: []string{"/100%2525/off", "/100"}},
		// fasthttp reads an escaped slash as a slash, in the attribute as in a request path.
		{name: "slash", path: "/a%2Fb", sent: []string{"/a%2Fb/c", "/a/b/c"}, not: []string{"/a", "/a/c"}},
		{name: "unreserved character", path: "/%61pp", sent: []string{"/app/x"}, not: []string{"/"}},
		{name: "dot segment", path: "/a/%2E%2E/b", sent: []string{"/b/x"}, not: []string{"/a/x", "/"}},
		// The path of a fasthttp.Cookie holds no ";": the attribute is kept as written, and the cookie is not sent.
		{name: "semicolon", path: "/a%3Bb", not: []string{"/a%3Bb/x", "/ab/x", "/a", "/"}},
		{name: "no escape", path: "/my app", sent: []string{"/my%20app/home"}, not: []string{"/my"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			clientTestCReceiveURL(t, jar, site+"/set", "a=1; Path="+tc.path, "a=2; Path="+tc.path)
			for _, path := range tc.sent {
				require.Equal(t, "a=2", cookieHeaderFor(jar, site+path), path)
			}
			for _, path := range tc.not {
				require.Empty(t, cookieHeaderFor(jar, site+path), path)
			}
			require.Len(t, jar.hostCookies["example.com"], 1, "the second cookie replaces the first")
			if len(tc.sent) > 0 {
				stored := string(jar.hostCookies["example.com"][0].cookie.Path())
				require.Equal(t, string(clientTestCURI(t, site+tc.path).Path()), stored, "as a request path reads")
			}
		})
	}

	t.Run("one cookie with the path Set gives it", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)
		c := clientTestCCookie(t, "a", "1")
		c.SetPath("/caf%C3%A9")
		jar.Set(clientTestCURI(t, site+"/"), c)
		clientTestCReceiveURL(t, jar, site+"/", "a=2; Path=/caf%C3%A9")

		require.Len(t, jar.hostCookies["example.com"], 1)
		require.Equal(t, "a=2", cookieHeaderFor(jar, site+"/caf%C3%A9/menu"))
	})

	for _, asBuilt := range []bool{false, true} {
		t.Run("sent back, path as built="+strconv.FormatBool(asBuilt), func(t *testing.T) {
			t.Parallel()
			client := clientTestAClient(t, func(app *fiber.App) {
				app.Get("/*", func(c fiber.Ctx) error {
					c.Set(fiber.HeaderSetCookie, "a=1; Path=/caf%C3%A9")
					return c.SendString(c.Get(fiber.HeaderCookie))
				})
			}).SetCookieJar(clientTestCJar(t)).SetDisablePathNormalizing(asBuilt)

			require.Empty(t, clientTestBClientGet(t, client, site+"/caf%C3%A9/order").String())
			require.Equal(t, "a=1", clientTestBClientGet(t, client, site+"/caf%C3%A9/menu").String())
		})
	}
}

// Test_CookieJar_BoundsCookiesPerHost checks the per-host ceiling. Scoping
// path-less cookies to their default-path lets one origin mint an entry per
// directory it serves, so the host cap alone no longer bounds the jar.
func Test_CookieJar_BoundsCookiesPerHost(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)

	for i := range 500 {
		clientTestCReceive(jar, "example.com", fmt.Sprintf("/u/%d/x", i), "a=1")
	}

	require.LessOrEqual(t, len(jar.hostCookies["example.com"]), maxCookiesPerHost)
}

// Test_CookieJar_PerHostEvictionPrefersExpired pins the first half of
// enforceHostCookieLimitLocked: when a host is over its ceiling, expired entries
// are dropped before any live one is considered, and the remaining eviction is
// least-recently-written rather than oldest-created. A cookie the server keeps
// re-sending must therefore survive a flood of one-off cookies, which is exactly
// the pressure default-path scoping creates.
func Test_CookieJar_PerHostEvictionPrefersExpired(t *testing.T) {
	t.Parallel()
	const host = "example.com"
	jar := clientTestCJar(t)
	jar.hostCookies = make(map[string][]storedCookie)

	now := time.Now()

	// One live cookie written first, so it is the least-recently-written of the
	// live entries and would be the eviction victim if expiry were not checked.
	jar.hostCookies[host] = append(jar.hostCookies[host],
		clientTestCStored("oldest", fasthttp.CookieExpireUnlimited, jar.nextSeqLocked()))

	// Fill past the ceiling with already-expired cookies.
	for i := range maxCookiesPerHost {
		jar.hostCookies[host] = append(jar.hostCookies[host],
			clientTestCStored(fmt.Sprintf("dead%d", i), now.Add(-time.Hour), jar.nextSeqLocked()))
	}
	require.Greater(t, len(jar.hostCookies[host]), maxCookiesPerHost)

	jar.enforceHostCookieLimitLocked(host)

	// Every expired entry is gone and the single live one survived, even though
	// it was written first.
	require.Len(t, jar.hostCookies[host], 1)
	require.Equal(t, "oldest", string(jar.hostCookies[host][0].cookie.Key()))
}

// Test_CookieJar_PerHostEvictionDropsEmptyKey covers the case where dropping
// expired entries leaves nothing behind: the storage key must be deleted rather
// than left mapped to an empty slice, which would keep an entry in hostCookies
// forever and count against the jar's host ceiling.
func Test_CookieJar_PerHostEvictionDropsEmptyKey(t *testing.T) {
	t.Parallel()
	const host = "example.com"
	jar := clientTestCJar(t)
	jar.hostCookies = make(map[string][]storedCookie)

	past := time.Now().Add(-time.Hour)
	for i := range maxCookiesPerHost + 1 {
		jar.hostCookies[host] = append(jar.hostCookies[host],
			clientTestCStored(fmt.Sprintf("dead%d", i), past, jar.nextSeqLocked()))
	}

	jar.enforceHostCookieLimitLocked(host)

	_, ok := jar.hostCookies[host]
	require.False(t, ok, "a host left with no live cookies must be removed from the map")
}

// Test_CookieJar_PerHostEvictionDropsLeastRecentlyWritten covers the other half:
// with nothing expired, the entries evicted are the ones written longest ago,
// and re-writing a cookie refreshes its recency.
func Test_CookieJar_PerHostEvictionDropsLeastRecentlyWritten(t *testing.T) {
	t.Parallel()
	const host = "example.com"
	jar := clientTestCJar(t)

	// Fill the host to exactly its ceiling, each cookie on its own path so they
	// are distinct entries rather than replacements.
	for i := range maxCookiesPerHost {
		clientTestCSetByHost(t, jar, fmt.Sprintf("k%d=v; path=/p%d", i, i))
	}
	require.Len(t, jar.hostCookies[host], maxCookiesPerHost)

	// Re-write the very first cookie so it becomes the most recently written.
	clientTestCSetByHost(t, jar, "k0=v2; path=/p0")
	require.Len(t, jar.hostCookies[host], maxCookiesPerHost, "a re-write must replace, not grow")

	// Now push one more distinct cookie in, forcing a single eviction.
	clientTestCSetByHost(t, jar, "extra=v; path=/extra")

	require.Len(t, jar.hostCookies[host], maxCookiesPerHost)

	names := make(map[string]string, maxCookiesPerHost)
	for _, sc := range jar.hostCookies[host] {
		names[string(sc.cookie.Key())] = string(sc.cookie.Value())
	}
	require.Contains(t, names, "extra", "the newest cookie must be kept")
	require.Contains(t, names, "k0", "the refreshed cookie must survive on recency")
	require.Equal(t, "v2", names["k0"], "and it must hold the re-written value")
	require.NotContains(t, names, "k1", "the least recently written cookie is the victim")
}

// Test_CookieJar_PerHostEvictionDropsSecureLast pins the eviction order of a
// full key for a plain-HTTP response (RFC 6265bis Section 5.7): entries without
// Secure go first, and recency decides inside each group. Any other write goes
// by recency alone.
func Test_CookieJar_PerHostEvictionDropsSecureLast(t *testing.T) {
	t.Parallel()
	const host = "example.com"
	newest := fmt.Sprintf("c%d", maxCookiesPerHost)
	for _, tc := range []struct {
		name       string
		secure     func(i int) bool // whether the i-th cookie written is Secure
		evicted    string
		keepSecure bool // the write comes from a plain-HTTP response
	}{
		{
			name:   "the oldest without Secure, behind an older Secure one",
			secure: func(i int) bool { return i == 0 }, evicted: "c1", keepSecure: true,
		},
		{
			name:   "the only one without Secure, though the newest",
			secure: func(i int) bool { return i != maxCookiesPerHost }, evicted: newest, keepSecure: true,
		},
		{
			name:   "the oldest when all are Secure",
			secure: func(int) bool { return true }, evicted: "c0", keepSecure: true,
		},
		{
			name:   "the oldest when none is Secure",
			secure: func(int) bool { return false }, evicted: "c0", keepSecure: true,
		},
		{
			name:   "the oldest, Secure or not, for any other write",
			secure: func(i int) bool { return i == 0 }, evicted: "c0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			jar.hostCookies = make(map[string][]storedCookie)
			for i := range maxCookiesPerHost + 1 {
				sc := clientTestCStored(fmt.Sprintf("c%d", i), fasthttp.CookieExpireUnlimited, jar.nextSeqLocked())
				sc.cookie.SetSecure(tc.secure(i))
				jar.hostCookies[host] = append(jar.hostCookies[host], sc)
			}

			jar.trimHostCookiesLocked(host, tc.keepSecure)

			require.Len(t, jar.hostCookies[host], maxCookiesPerHost)
			for _, sc := range jar.hostCookies[host] {
				require.NotEqual(t, tc.evicted, string(sc.cookie.Key()))
			}
		})
	}
}

// Test_CookieJar_FullKeyOfSecureCookies covers the writes that go by recency
// alone, a response over https and the application's setters: a cookie without
// Secure is stored in a key full of Secure ones, at the cost of the least
// recently written. A plain-HTTP response loses its own cookie there instead.
func Test_CookieJar_FullKeyOfSecureCookies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		from   string // URL of the response that sets the cookie, empty for the setter
		stored bool
	}{
		{name: "a response over https", from: "https://example.com/", stored: true},
		{name: "a setter", stored: true},
		{name: "a plain-HTTP response", from: "http://example.com/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			for i := range maxCookiesPerHost {
				clientTestCReceiveURL(t, jar, "https://example.com/", fmt.Sprintf("s%d=1; Secure; Path=/", i))
			}

			written := jar.hostSeq["example.com"]

			if tc.from == "" {
				jar.SetKeyValue("example.com", "session", "abc")
			} else {
				clientTestCReceiveURL(t, jar, tc.from, "session=abc; Path=/")
			}

			pairs := clientTestCPairs(jar.Get(clientTestCURI(t, "https://example.com/")))
			require.Len(t, pairs, maxCookiesPerHost)
			if tc.stored {
				require.Contains(t, pairs, "session=abc")
				require.NotContains(t, pairs, "s0=1")
				require.Greater(t, jar.hostSeq["example.com"], written)
				return
			}
			require.NotContains(t, pairs, "session=abc")
			require.Contains(t, pairs, "s0=1")
			require.Equal(t, written, jar.hostSeq["example.com"], "a dropped write leaves the key's recency alone")
		})
	}
}

// Test_CookieJar_RelativePathUsesDefaultPath covers RFC 6265 Section 5.2.4:
// a Path attribute that does not begin with "/" is unusable and must fall back
// to the default-path. fasthttp's ParseBytes stores such a value verbatim, so
// without the fallback the cookie could never match any request path while
// still occupying one of the per-host slots.
func Test_CookieJar_RelativePathUsesDefaultPath(t *testing.T) {
	t.Parallel()
	for _, attr := range []string{"admin", "./admin", "../admin"} {
		t.Run(attr, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)

			clientTestCReceive(jar, "example.com", "/dir/page", "a=1; Path="+attr)

			require.Equal(t, "a=1", cookieHeaderFor(jar, "http://example.com/dir/x"))
			require.Empty(t, cookieHeaderFor(jar, "http://example.com/other"))
		})
	}
}

// Test_CookieJar_EvictsLeastRecentlyWritten checks that a cookie the server
// keeps refreshing survives eviction pressure from one-off cookies, which is
// exactly the pressure default-path scoping creates.
func Test_CookieJar_EvictsLeastRecentlyWritten(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)

	clientTestCReceive(jar, "example.com", "/login", "session=SECRET; Path=/")
	for i := range maxCookiesPerHost * 2 {
		// Each directory mints its own entry for the same cookie name.
		clientTestCReceive(jar, "example.com", fmt.Sprintf("/page/%d/x", i), "pref=1")
		// The server re-sends the session cookie on every response.
		clientTestCReceive(jar, "example.com", "/login", "session=SECRET; Path=/")
	}

	require.LessOrEqual(t, len(jar.hostCookies["example.com"]), maxCookiesPerHost)
	require.Equal(t, "session=SECRET", cookieHeaderFor(jar, "http://example.com/account"))
}

// Test_CookieJar_BoundsCookiesPerRequest checks the ceiling on what one
// request carries. The per-key cap alone does not bound it: a host-only cookie
// plus one Domain= cookie per parent label live under different keys and all
// domain-match the same request, so a host deep in a DNS tree could otherwise
// multiply its allowance by its label count.
func Test_CookieJar_BoundsCookiesPerRequest(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)

	const host = "a.b.c.d.example.com"
	for _, domain := range []string{"", "b.c.d.example.com", "c.d.example.com", "d.example.com", "example.com"} {
		for i := range maxCookiesPerHost * 2 {
			attr := fmt.Sprintf("c%d_%d=v; Path=/", len(domain), i)
			if domain != "" {
				attr += "; Domain=" + domain
			}
			clientTestCReceive(jar, host, "/", attr)
		}
	}

	// The cap belongs to the wire, so it is the request that must be bounded.
	req := clientTestPooled(t, fasthttp.AcquireRequest, fasthttp.ReleaseRequest)
	req.SetRequestURI("http://" + host + "/")
	jar.dumpCookiesToReq(req)

	written := 0
	for range req.Header.Cookies() {
		written++
	}
	require.LessOrEqual(t, written, maxCookiesPerRequest)
	require.NotZero(t, written, "the request should still carry cookies")

	// Get is a storage query, not a wire operation: it must report every stored
	// cookie matching the URI, well past maxCookiesPerRequest. Capping it there
	// silently hid cookies that remain in the jar.
	uri := clientTestCURI(t, "http://"+host+"/")

	got := clientTestCPairs(jar.Get(uri))
	require.Greater(t, len(got), maxCookiesPerRequest, "Get must not apply the per-request wire cap")
}

// Test_CookieJar_AttributesCookiesToRespondingHost asserts that Set-Cookie from
// a redirect target is stored against that target, not against the host the
// caller originally addressed. Crediting it to the original host would let any
// redirect target plant cookies for an origin it does not control, and those
// cookies would then ride along on every later request to that origin.
func Test_CookieJar_AttributesCookiesToRespondingHost(t *testing.T) {
	t.Parallel()
	routes := func(app *fiber.App) {
		app.Get("/start", func(c fiber.Ctx) error {
			return c.Redirect().Status(fiber.StatusFound).To("http://attacker.example/plant")
		})
		app.Get("/plant", func(c fiber.Ctx) error {
			c.Cookie(&fiber.Cookie{Name: "session", Value: "planted"})
			return c.SendString("ok")
		})
		app.Get("/direct", func(c fiber.Ctx) error {
			c.Cookie(&fiber.Cookie{Name: "session", Value: "legitimate"})
			return c.SendString("ok")
		})
	}

	jarCookies := func(t *testing.T, jar *CookieJar, host string) map[string]string {
		t.Helper()

		out := make(map[string]string)
		for _, ck := range jarGet(t, jar, "http://"+host+"/") {
			out[string(ck.Key())] = string(ck.Value())
			fasthttp.ReleaseCookie(ck) // Get hands back copies it acquired from the pool.
		}
		return out
	}

	t.Run("redirect target cannot plant cookies for the origin", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)
		client := clientTestAClient(t, routes).SetCookieJar(jar)

		clientTestBClientGet(t, client, "http://good.example/start", Config{MaxRedirects: 5})

		require.Empty(t, jarCookies(t, jar, "good.example"))
		require.Equal(t, map[string]string{"session": "planted"}, jarCookies(t, jar, "attacker.example"))
	})

	t.Run("a response with no redirect is still stored", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)
		client := clientTestAClient(t, routes).SetCookieJar(jar)

		clientTestBClientGet(t, client, "http://good.example/direct")

		require.Equal(t, map[string]string{"session": "legitimate"}, jarCookies(t, jar, "good.example"))
	})
}

// Test_CookieJar_ReadsRedirects covers the Set-Cookie of a redirect that is followed, which a user
// agent processes as that of any other response (RFC 6265 Section 3). Only the response a chain ended
// with reached the jar: a login that answers 302 with the session cookie was followed to the page
// behind it without that cookie, the jar never held it, and a cookie a redirect expired stayed in it.
func Test_CookieJar_ReadsRedirects(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)
	client := clientTestAClient(t, func(app *fiber.App) {
		app.Get("/prime", func(c fiber.Ctx) error {
			c.Set(fiber.HeaderSetCookie, "keep=1; Path=/")
			return c.SendString("primed")
		})
		app.Get("/login", func(c fiber.Ctx) error {
			c.Set(fiber.HeaderSetCookie, "sid=abc; Path=/")
			return c.Redirect().Status(fiber.StatusFound).To("/home")
		})
		app.Get("/logout", func(c fiber.Ctx) error {
			c.Set(fiber.HeaderSetCookie, "keep=; Path=/; Max-Age=0")
			return c.Redirect().Status(fiber.StatusFound).To("/bye")
		})
		app.Get("/open", func(c fiber.Ctx) error {
			c.Set(fiber.HeaderSetCookie, "opened=1; Path=/")
			return c.Redirect().Status(fiber.StatusFound).To("com.example.app:/callback")
		})
		app.Get("/*", func(c fiber.Ctx) error { return c.SendString(c.Get(fiber.HeaderCookie)) })
	}).SetCookieJar(jar)

	// sent is the Cookie header the last request of the chain for path went out with.
	sent := func(path string) string {
		return clientTestBClientGet(t, client, "http://example.com"+path, Config{MaxRedirects: 5}).String()
	}
	stored := func() []string { return clientTestCPairs(jarGet(t, jar, "http://example.com/")) }

	require.Equal(t, "primed", sent("/prime"))
	require.Equal(t, "keep=1; sid=abc", sent("/login"), "the hop after the redirect carries what it set")
	require.Equal(t, []string{"keep=1", "sid=abc"}, stored(), "and the jar holds it")
	require.Equal(t, "keep=1; sid=abc", sent("/home"))

	require.Equal(t, "sid=abc", sent("/logout"), "the hop after the redirect goes without what it expired")
	require.Equal(t, []string{"sid=abc"}, stored())
	require.Equal(t, "sid=abc", sent("/after"))

	// A redirect with nothing to fetch is the answer of its chain, and is read as any last response.
	answer := clientTestBClientGet(t, client, "http://example.com/open", Config{MaxRedirects: 5})
	require.Equal(t, fiber.StatusFound, answer.StatusCode())
	require.Equal(t, []string{"sid=abc", "opened=1"}, stored())
}

// Test_CookieJar_RedirectChain covers what the hops of a chain carry once a redirect has set or expired
// a cookie: under that name, what the jar sends to the hop, so that a cookie a redirect set reaches no
// host the jar would not send it to. The cookies the request started with stay as the chain carries
// them, to a subdomain included, under every other name.
func Test_CookieJar_RedirectChain(t *testing.T) {
	t.Parallel()
	const site, tls = "http://example.com", "https://example.com"
	const sub, other = "http://sub.example.com", "http://attacker.example"
	type hops = []stubRedirectCall
	found := clientTestCFoundWith
	for _, tc := range []struct {
		wantErr error
		name    string
		start   string   // the URL requested
		cookie  string   // the Cookie header it is requested with
		calls   hops     // the answers; a 200 follows the last
		want    []string // the URL and the Cookie header of each request sent
		holds   []string // a URL and the Cookie header the jar gives a request for it afterwards
		limit   int      // 5 when left unset
	}{
		{
			name: "set by a redirect", start: site + "/login", calls: hops{found("/home", "sid=abc; Path=/")},
			want: []string{site + "/login|", site + "/home|sid=abc"}, holds: []string{site + "/|sid=abc"},
		},
		{
			name: "added to what the request carries", start: site + "/login", cookie: "a=1",
			calls: hops{found("/home", "sid=abc; Path=/")},
			want:  []string{site + "/login|a=1", site + "/home|a=1; sid=abc"},
		},
		{
			name: "in place of the cookie of its name", start: site + "/login", cookie: "sid=old; a=1",
			calls: hops{found("/home", "sid=new; Path=/")},
			want:  []string{site + "/login|sid=old; a=1", site + "/home|sid=new; a=1"},
		},
		{
			name: "expired by Max-Age", start: site + "/logout", cookie: "keep=1; a=1",
			calls: hops{found("/bye", "keep=; Path=/; Max-Age=0")},
			want:  []string{site + "/logout|keep=1; a=1", site + "/bye|a=1"},
		},
		{
			name: "expired by Expires", start: site + "/logout", cookie: "keep=1; a=1",
			calls: hops{found("/bye", "keep=; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT")},
			want:  []string{site + "/logout|keep=1; a=1", site + "/bye|a=1"},
		},
		{
			name: "kept for the hops after the next", start: site + "/login",
			calls: hops{found("/a", "sid=abc; Path=/"), found("/b"), found("/c")},
			want:  []string{site + "/login|", site + "/a|sid=abc", site + "/b|sid=abc", site + "/c|sid=abc"},
		},
		{
			name: "set again and expired by later redirects", start: site + "/login",
			calls: hops{found("/a", "v=1; Path=/"), found("/b", "v=2; Path=/"), found("/c", "v=; Path=/; Max-Age=0")},
			want:  []string{site + "/login|", site + "/a|v=1", site + "/b|v=2", site + "/c|"},
			holds: []string{site + "/|"},
		},
		{
			name: "sent where its Path leads", start: site + "/login",
			calls: hops{found("/home", "p=1; Path=/admin"), found("/admin/x")},
			want:  []string{site + "/login|", site + "/home|", site + "/admin/x|p=1"},
		},
		{
			name: "filed under the directory of the redirect", start: site + "/dir/login",
			calls: hops{found("/other", "d=1"), found("/dir/x")},
			want:  []string{site + "/dir/login|", site + "/other|", site + "/dir/x|d=1"},
			holds: []string{site + "/|", site + "/dir/y|d=1"},
		},
		{
			name: "over https with Secure", start: tls + "/login", calls: hops{found("/home", "sid=1; Secure; Path=/")},
			want: []string{tls + "/login|", tls + "/home|sid=1"}, holds: []string{tls + "/|sid=1", site + "/|"},
		},
		{
			name: "refused by the jar", start: site + "/login", cookie: "sid=mine",
			calls: hops{found("/home", "sid=1; Secure; Path=/", "sid=2; Domain=other.example", "=sid=3; Path=/")},
			want:  []string{site + "/login|sid=mine", site + "/home|sid=mine"}, holds: []string{site + "/|"},
		},
		{
			name: "host-only cookie of a subdomain", start: site + "/start", cookie: "a=1",
			calls: hops{found(sub + "/1"), found("/2", "x=1; Path=/"), found(site + "/3")},
			want:  []string{site + "/start|a=1", sub + "/1|a=1", sub + "/2|a=1; x=1", site + "/3|a=1"},
			holds: []string{sub + "/|x=1", site + "/|"},
		},
		{
			name: "Domain cookie for a subdomain", start: site + "/start",
			calls: hops{found(sub+"/1", "x=1; Domain=example.com; Path=/")},
			want:  []string{site + "/start|", sub + "/1|x=1"},
		},
		{
			name: "cookie of another host", start: site + "/start", cookie: "session=real",
			calls: hops{found(other + "/1"), found("/2", "session=planted; Path=/"), found(site + "/back")},
			want:  []string{site + "/start|session=real", other + "/1|", other + "/2|session=planted", site + "/back|"},
			holds: []string{other + "/|session=planted", site + "/|"},
		},
		{
			name: "redirect past the limit", start: site + "/login", limit: 1, wantErr: fasthttp.ErrTooManyRedirects,
			calls: hops{found("/a", "one=1; Path=/"), found("/b", "two=2; Path=/")},
			want:  []string{site + "/login|", site + "/a|one=1"}, holds: []string{site + "/|one=1; two=2"},
		},
		{
			name: "redirect without a Location", start: site + "/login", wantErr: fasthttp.ErrMissingLocation,
			calls: hops{{status: new(fasthttp.StatusFound), cookies: []string{"c=1; Path=/"}}},
			want:  []string{site + "/login|"}, holds: []string{site + "/|c=1"},
		},
		{
			name: "redirect to a Location that is refused", start: tls + "/login", wantErr: ErrRedirectDowngrade,
			calls: hops{found(site+"/x", "c=1; Path=/")},
			want:  []string{tls + "/login|"}, holds: []string{tls + "/|c=1"},
		},
		{
			// The caller gets this response, and its response hooks read the cookies.
			name: "redirect that is the answer", start: site + "/login",
			calls: hops{found("mailto:user@example.com", "c=1; Path=/")},
			want:  []string{site + "/login|"}, holds: []string{site + "/|"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			sent, err := clientTestCChain(t, jar, tc.start, tc.cookie, cmp.Or(tc.limit, 5), tc.calls...)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.want, sent)
			for _, held := range tc.holds {
				url, want, _ := strings.Cut(held, "|")
				require.Equal(t, want, cookieHeaderFor(jar, url), url)
			}
		})
	}

	// Once a redirect has set a name, the jar's own cookie of that name is what a hop carries.
	t.Run("the jar's cookie for a name a redirect set", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)
		clientTestCReceive(jar, "sub.example.com", "/", "sid=sub; Path=/")

		sent, err := clientTestCChain(t, jar, site+"/start", "sid=mine", 5, found(sub+"/1", "sid=site; Path=/"))
		require.NoError(t, err)
		require.Equal(t, []string{site + "/start|sid=mine", sub + "/1|sid=sub"}, sent)
	})

	t.Run("without a jar", func(t *testing.T) {
		t.Parallel()
		sent, err := clientTestCChain(t, nil, site+"/login", "a=1", 5, found("/home", "sid=abc; Path=/"))
		require.NoError(t, err)
		require.Equal(t, []string{site + "/login|a=1", site + "/home|a=1"}, sent)
	})
}

// clientTestCChain sends a GET for start with the Cookie header cookie through the redirect loop, which
// reads its cookies through jar and gets the answers of calls. It returns the URL and the Cookie header
// of each request sent, joined by "|", and the error the chain ended on.
func clientTestCChain(
	t *testing.T, jar *CookieJar, start, cookie string, limit int, calls ...stubRedirectCall,
) ([]string, error) {
	t.Helper()

	req, resp := clientTestCReqResp(t)
	req.SetRequestURI(start)
	if cookie != "" {
		req.Header.Set(fasthttp.HeaderCookie, cookie)
	}

	var sent []string
	client := &stubRedirectClient{calls: calls, onRequest: func(req *fasthttp.Request) {
		sent = append(sent, req.URI().String()+"|"+string(req.Header.Peek(fasthttp.HeaderCookie)))
	}}
	err := doRedirectsWithClient(req, resp, &redirectOptions{maxRedirects: limit, jar: jar}, client)

	return sent, err
}

// Test_CookieJar_RedirectCookieNamesAreBounded checks the list of names a chain keeps: a response decides
// how many cookies it names, so the list takes each once and no more than maxRedirectCookieNames.
func Test_CookieJar_RedirectCookieNamesAreBounded(t *testing.T) {
	t.Parallel()
	var names cookieNames
	name := []byte("c0")
	for i := range 2 * maxRedirectCookieNames {
		names.add(name)
		names.add([]byte("c" + strconv.Itoa(i)))
	}
	require.Len(t, names, maxRedirectCookieNames)
	require.Equal(t, "c0", string(names[0]))
	require.Equal(t, "c1", string(names[1]))

	name[1] = '9'
	require.Equal(t, "c0", string(names[0]), "the list keeps a copy")

	require.NotPanics(t, func() { (*cookieNames)(nil).add(name) })
}

// Test_CookieJar_KeepsQuotedValues covers a cookie value in double quotes. The value is what follows the
// first "=" with only the whitespace around it removed (RFC 6265 Section 5.2), so the quotes are part of
// it. fasthttp parses the value without them, and the jar answered a cookie set as pref="dark mode" with
// pref=dark mode, another value than the server set.
func Test_CookieJar_KeepsQuotedValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ setCookie, want string }{
		{setCookie: `pref="dark mode"; Path=/`, want: `pref="dark mode"`},
		{setCookie: `tok="YWJj"`, want: `tok="YWJj"`},
		{setCookie: `empty=""; Path=/`, want: `empty=""`},
		{setCookie: `eq="a=b"; Path=/`, want: `eq="a=b"`},
		{setCookie: "sp= \t\"a b\"\t ; Path=/", want: `sp="a b"`},
		{setCookie: `bare=a b; Path=/`, want: `bare=a b`},
	} {
		t.Run(tc.setCookie, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			clientTestCReceive(jar, "example.com", "/", tc.setCookie)
			require.Equal(t, tc.want, cookieHeaderFor(jar, "http://example.com/"))
			require.Equal(t, []string{tc.want}, clientTestCPairs(jarGet(t, jar, "http://example.com/")))
		})
	}

	t.Run("sent back as the server set it", func(t *testing.T) {
		t.Parallel()
		client := clientTestAClient(t, func(app *fiber.App) {
			app.Get("/set", func(c fiber.Ctx) error {
				c.Set(fiber.HeaderSetCookie, `pref="dark mode"; Path=/`)
				return c.SendString("set")
			})
			app.Get("/", func(c fiber.Ctx) error { return c.SendString(c.Get(fiber.HeaderCookie)) })
		}).SetCookieJar(clientTestCJar(t))

		set := clientTestBClientGet(t, client, "http://example.com/set")
		require.Equal(t, "dark mode", string(set.Cookies()[0].Value()), "Response.Cookies reads it as fasthttp parses it")
		require.Equal(t, `pref="dark mode"`, clientTestBClientGet(t, client, "http://example.com/").String())
	})
}

// Test_CookieJar_ResponseCookieRules covers what RFC 6265bis Section 5.7 asks of
// a cookie a response sets: Secure needs a response over https, and a __Secure-
// or __Host- name needs the attributes its prefix stands for.
func Test_CookieJar_ResponseCookieRules(t *testing.T) {
	t.Parallel()
	const tls, plain, sibling = "https://example.com/", "http://example.com/", "https://evil.example.com/"
	for _, tc := range []struct {
		name      string
		from      string // URL of the request the response answers
		setCookie string
		want      string // the pair sent to https://example.com/ afterwards, empty when refused
	}{
		{name: "Secure over https", from: tls, setCookie: "sid=1; Secure; Path=/", want: "sid=1"},
		{name: "Secure over plain HTTP", from: plain, setCookie: "sid=1; Secure; Path=/"},
		{name: "no Secure over plain HTTP", from: plain, setCookie: "sid=1; Path=/", want: "sid=1"},
		{name: "__Secure- with Secure", from: tls, setCookie: "__Secure-sid=1; Secure; Path=/", want: "__Secure-sid=1"},
		{
			name: "__Secure- with a Domain", from: sibling,
			setCookie: "__Secure-sid=1; Secure; Domain=example.com", want: "__Secure-sid=1",
		},
		{name: "__Secure- without Secure", from: tls, setCookie: "__Secure-sid=1; Path=/"},
		{name: "__SECURE- without Secure", from: tls, setCookie: "__SECURE-sid=1; Path=/"},
		{name: "__Secure- over plain HTTP", from: plain, setCookie: "__Secure-sid=1; Secure; Path=/"},
		{name: "__Secure- without Secure over plain HTTP", from: plain, setCookie: "__Secure-sid=1; Path=/"},
		{
			name: "__Host- with Secure and Path=/", from: tls,
			setCookie: "__Host-sid=1; Secure; Path=/", want: "__Host-sid=1",
		},
		{
			name: "__Host- with an empty Domain", from: tls,
			setCookie: "__Host-sid=1; Secure; Domain=; Path=/", want: "__Host-sid=1",
		},
		{
			name: "__Host- with its host as Domain", from: tls,
			setCookie: "__Host-sid=1; Secure; Domain=example.com; Path=/",
		},
		{
			name: "__Host- with a Domain from a sibling", from: sibling,
			setCookie: "__Host-sid=1; Secure; Domain=example.com; Path=/",
		},
		{
			name: "__hOsT- with a Domain from a sibling", from: sibling,
			setCookie: "__hOsT-sid=1; Secure; Domain=example.com; Path=/",
		},
		{name: "__Host- without Secure", from: tls, setCookie: "__Host-sid=1; Path=/"},
		{name: "__Host- without a Path", from: tls, setCookie: "__Host-sid=1; Secure"},
		{name: "__Host- with another Path", from: tls + "app", setCookie: "__Host-sid=1; Secure; Path=/app"},
		{name: "__Host- over plain HTTP", from: plain, setCookie: "__Host-sid=1; Secure; Path=/"},
		{name: "a prefix inside the name", from: plain, setCookie: "x__Host-sid=1; Path=/", want: "x__Host-sid=1"},
		{
			// Stored: only a __Host- name rules this out.
			name: "no prefix, a Domain from a sibling", from: sibling,
			setCookie: "sid=1; Secure; Domain=example.com", want: "sid=1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)

			clientTestCReceiveURL(t, jar, tc.from, tc.setCookie)

			if tc.want == "" {
				require.Empty(t, jar.hostCookies)
				return
			}
			require.Equal(t, []string{tc.want}, clientTestCPairs(jar.Get(clientTestCURI(t, tls))))
		})
	}
}

// Test_CookieJar_PlainHTTPLeavesSecureCookiesAlone covers the other half of RFC
// 6265bis Section 5.7: a plain-HTTP response cannot set a cookie that would
// overlay a Secure cookie the jar holds, one of the same name with a related
// domain and a path that covers the new cookie's.
func Test_CookieJar_PlainHTTPLeavesSecureCookiesAlone(t *testing.T) {
	t.Parallel()
	type step struct{ url, setCookie string }
	held := step{"https://example.com/", "sid=tls; Secure; Path=/"}
	for _, tc := range []struct {
		name string
		held step     // the Secure cookie stored first
		then step     // the response that follows
		at   string   // a request URL
		want []string // the pairs the jar has for it afterwards, none when left empty
	}{
		{
			name: "the same name, domain and path is refused", held: held,
			then: step{"http://example.com/", "sid=plain; Path=/"},
			at:   "https://example.com/", want: []string{"sid=tls"},
		},
		{
			name: "a longer path is refused", held: held,
			then: step{"http://example.com/", "sid=plain; Path=/account"},
			at:   "https://example.com/account", want: []string{"sid=tls"},
		},
		{
			name: "a parent Domain from a sibling is refused",
			held: step{"https://app.example.com/", "sid=tls; Secure; Path=/"},
			then: step{"http://evil.example.com/", "sid=plain; Domain=example.com; Path=/account"},
			at:   "https://app.example.com/account", want: []string{"sid=tls"},
		},
		{
			name: "a subdomain under a Secure Domain cookie is refused",
			held: step{"https://example.com/", "sid=tls; Secure; Domain=example.com; Path=/"},
			then: step{"http://app.example.com/", "sid=plain; Path=/account"},
			at:   "https://app.example.com/account", want: []string{"sid=tls"},
		},
		{
			name: "a deletion is refused", held: held,
			then: step{"http://example.com/", "sid=; Max-Age=0; Path=/"},
			at:   "https://example.com/", want: []string{"sid=tls"},
		},
		{
			name: "an IP address is no exception",
			held: step{"https://127.0.0.1/", "sid=tls; Secure; Path=/"},
			then: step{"http://127.0.0.1/", "sid=plain; Path=/"},
			at:   "https://127.0.0.1/", want: []string{"sid=tls"},
		},
		{
			name: "a single-label host is no exception",
			held: step{"https://localhost/", "sid=tls; Secure; Path=/"},
			then: step{"http://localhost/", "sid=plain; Path=/"},
			at:   "https://localhost/", want: []string{"sid=tls"},
		},
		{
			name: "another name is stored", held: held,
			then: step{"http://example.com/", "other=plain; Path=/"},
			at:   "https://example.com/", want: []string{"sid=tls", "other=plain"},
		},
		{
			name: "a path the Secure cookie does not cover is stored",
			held: step{"https://example.com/admin", "sid=tls; Secure; Path=/admin"},
			then: step{"http://example.com/", "sid=plain; Path=/"},
			at:   "https://example.com/admin", want: []string{"sid=tls", "sid=plain"},
		},
		{
			name: "a sibling's host-only cookie does not count",
			held: step{"https://a.example.com/", "sid=tls; Secure; Path=/"},
			then: step{"http://b.example.com/", "sid=plain; Path=/"},
			at:   "http://b.example.com/", want: []string{"sid=plain"},
		},
		{
			name: "another site does not count",
			held: step{"https://example.org/", "sid=tls; Secure; Path=/"},
			then: step{"http://example.com/", "sid=plain; Path=/"},
			at:   "http://example.com/", want: []string{"sid=plain"},
		},
		{
			// Domains are compared by name alone, as in the draft: no public suffix lookup.
			name: "a parent domain above a public suffix counts all the same",
			held: step{"https://amazonaws.com/", "sid=tls; Secure; Domain=amazonaws.com; Path=/"},
			then: step{"http://tenant.execute-api.us-east-1.amazonaws.com/", "sid=plain; Path=/"},
			at:   "http://tenant.execute-api.us-east-1.amazonaws.com/",
		},
		{
			name: "a response over https replaces it, Secure or not", held: held,
			then: step{"https://example.com/", "sid=new; Path=/"},
			at:   "https://example.com/", want: []string{"sid=new"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)

			clientTestCReceiveURL(t, jar, tc.held.url, tc.held.setCookie)
			clientTestCReceiveURL(t, jar, tc.then.url, tc.then.setCookie)

			got := clientTestCPairs(jar.Get(clientTestCURI(t, tc.at)))
			if len(tc.want) == 0 {
				require.Empty(t, got)
				return
			}
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("a Secure cookie that has expired does not count", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)

		clientTestCReceiveURL(t, jar, held.url, "sid=tls; Secure; Path=/account")
		jar.hostCookies["example.com"][0].cookie.SetExpire(time.Now().Add(-time.Hour))
		clientTestCReceiveURL(t, jar, "http://example.com/", "sid=plain; Path=/account/x")

		got := clientTestCPairs(jar.Get(clientTestCURI(t, "https://example.com/account/x")))
		require.Equal(t, []string{"sid=plain"}, got)
	})

	t.Run("a Secure cookie the application stored counts as well", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)
		c := clientTestCCookie(t, "sid", "app")
		c.SetSecure(true)
		c.SetPath("/")
		jar.Set(clientTestCURI(t, held.url), c)

		clientTestCReceiveURL(t, jar, "http://example.com/", "sid=plain; Path=/")

		require.Equal(t, []string{"sid=app"}, clientTestCPairs(jar.Get(clientTestCURI(t, held.url))))
	})

	// The guard collected for one domain serves narrower ones and is collected again for a wider one.
	for _, tc := range []struct {
		name  string
		held  step
		lines []string // the Set-Cookie lines of one response from http://app.example.com/
		want  []string // the pairs a request to https://app.example.com/ carries afterwards
	}{
		{
			name:  "a wider Domain after a host-only cookie in one response",
			held:  step{"https://other.example.com/", "sid=tls; Secure; Path=/"},
			lines: []string{"first=1; Path=/", "sid=plain; Domain=example.com; Path=/"},
			want:  []string{"first=1"},
		},
		{
			name:  "a host-only cookie after a wider Domain in one response",
			held:  step{"https://example.com/", "sid=tls; Secure; Domain=example.com; Path=/"},
			lines: []string{"first=1; Domain=example.com; Path=/", "sid=plain; Path=/"},
			want:  []string{"sid=tls", "first=1"},
		},
		{
			// The wider guard holds the sibling's key, which the host-only cookie is still not checked against.
			name:  "a sibling's Secure cookie does not count after a wider Domain in one response",
			held:  step{"https://other.example.com/", "sid=tls; Secure; Path=/"},
			lines: []string{"first=1; Domain=example.com; Path=/", "sid=plain; Path=/"},
			want:  []string{"first=1", "sid=plain"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)

			clientTestCReceiveURL(t, jar, tc.held.url, tc.held.setCookie)
			clientTestCReceiveURL(t, jar, "http://app.example.com/", tc.lines...)

			require.Equal(t, tc.want, clientTestCPairs(jar.Get(clientTestCURI(t, "https://app.example.com/"))))
		})
	}
}

// Test_CookieJar_PlainHTTPDoesNotEvictSecureCookies covers the way around that
// rule: a plain-HTTP response that fills the key until the Secure cookie is
// evicted, and then sets the cookie that was refused.
func Test_CookieJar_PlainHTTPDoesNotEvictSecureCookies(t *testing.T) {
	t.Parallel()
	jar := clientTestCJar(t)
	clientTestCReceiveURL(t, jar, "https://example.com/", "sid=tls; Secure; Path=/")

	lines := make([]string, 0, maxCookiesPerHost*2+1)
	for i := range maxCookiesPerHost * 2 {
		lines = append(lines, fmt.Sprintf("filler%d=x; Path=/", i))
	}
	clientTestCReceiveURL(t, jar, "http://example.com/", append(lines, "sid=plain; Path=/")...)

	require.Len(t, jar.hostCookies["example.com"], maxCookiesPerHost)
	pairs := clientTestCPairs(jar.Get(clientTestCURI(t, "https://example.com/")))
	require.Contains(t, pairs, "sid=tls")
	require.NotContains(t, pairs, "sid=plain")
}

// Test_CookieJar_PlainHTTPDoesNotEvictSecureKeys covers the same way around through the key limit: a
// plain-HTTP response that needs a new key in a full jar evicts no key that holds a Secure cookie.
func Test_CookieJar_PlainHTTPDoesNotEvictSecureKeys(t *testing.T) {
	t.Parallel()
	const bank = "bank.example.com/"
	for _, tc := range []struct {
		name       string
		from       string   // scheme of the response from bank that needs a new key in the full jar
		want       []string // the pairs a request to bank over https carries afterwards
		fillSecure bool     // whether the keys written after bank's hold a Secure cookie as well
	}{
		{
			name: "a key without Secure goes in its place", from: "http",
			want: []string{"sid=tls", "filler=1", "more=1", "own=1"},
		},
		{
			// The cookies for the new key are dropped; the one for a key the jar holds is stored all the same.
			name: "no key goes when each holds a Secure cookie", from: "http",
			want: []string{"sid=tls", "own=1"}, fillSecure: true,
		},
		{
			name: "a response over https evicts the key least recently written", from: "https",
			want: []string{"filler=1", "more=1", "sid=new", "own=1"}, fillSecure: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			clientTestCReceiveURL(t, jar, "https://"+bank, "sid=tls; Secure; Path=/")
			scheme, fill := "http", "x=1; Path=/"
			if tc.fillSecure {
				scheme, fill = "https", "x=1; Secure; Path=/"
			}
			for i := range maxCookieJarHosts - 1 {
				clientTestCReceiveURL(t, jar, fmt.Sprintf("%s://h%d.example.org/", scheme, i), fill)
			}

			clientTestCReceiveURL(t, jar, tc.from+"://"+bank,
				"filler=1; Domain=example.com; Path=/", "more=1; Domain=example.com; Path=/",
				"sid=new; Path=/", "own=1; Path=/")

			require.Len(t, jar.hostCookies, maxCookieJarHosts)
			require.Equal(t, tc.want, clientTestCPairs(jar.Get(clientTestCURI(t, "https://"+bank))))
		})
	}
}

// Test_CookieJar_OneResponseJudgesEachCookieAlone checks the guard a plain-HTTP
// response collects once and reuses against collecting it anew for each cookie:
// its Set-Cookie lines must end up as if each had come in a response of its
// own. The names include an IP address and names that end in one, which
// domainMatch does not take for a parent.
func Test_CookieJar_OneResponseJudgesEachCookieAlone(t *testing.T) {
	t.Parallel()
	hosts := []string{
		"example.com", "app.example.com", "a.app.example.com", "other.example.com", "1.2.3.4", "node.1.2.3.4", "2.3.4",
	}
	paths := []string{"/", "/p", "/p/q"}
	// domainAttr returns a Domain attribute for one of host's own suffixes, or none.
	domainAttr := func(rng *rand.Rand, host string) string {
		labels := strings.Split(host, ".")
		if skip := rng.IntN(len(labels) + 1); skip < len(labels) {
			return "; Domain=" + strings.Join(labels[skip:], ".")
		}
		return ""
	}
	dump := func(jar *CookieJar) []string {
		var out []string
		for key, cookies := range jar.hostCookies {
			for _, sc := range cookies {
				c := sc.cookie
				out = append(out,
					fmt.Sprintf("%s %s=%s %s %t %t", key, c.Key(), c.Value(), c.Path(), c.Secure(), sc.isHostOnly))
			}
		}
		sort.Strings(out)
		return out
	}

	type held struct{ host, setCookie string }
	type scenario struct {
		host  string   // answers over plain HTTP
		held  []held   // the Secure cookies stored over https beforehand
		lines []string // the Set-Cookie lines of the plain-HTTP response
	}
	scenarios := []scenario{{
		host:  "node.1.2.3.4",
		held:  []held{{"1.2.3.4", "sid=tls; Secure; Path=/p"}},
		lines: []string{"first=1; Domain=2.3.4; Path=/p", "sid=plain; Path=/p"},
	}}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 400 {
		sc := scenario{host: hosts[rng.IntN(len(hosts))]}
		for _, h := range hosts {
			if rng.IntN(3) == 0 {
				sc.held = append(sc.held, held{h, "sid=tls; Secure; Path=/p" + domainAttr(rng, h)})
			}
		}
		for i := range 2 + rng.IntN(4) {
			name := []string{"sid", "other"}[rng.IntN(2)]
			path := paths[rng.IntN(len(paths))]
			sc.lines = append(sc.lines, fmt.Sprintf("%s=plain%d; Path=%s%s", name, i, path, domainAttr(rng, sc.host)))
		}
		scenarios = append(scenarios, sc)
	}

	for _, sc := range scenarios {
		together, apart := &CookieJar{}, &CookieJar{}
		for _, jar := range []*CookieJar{together, apart} {
			for _, h := range sc.held {
				clientTestCReceiveURL(t, jar, "https://"+h.host+"/", h.setCookie)
			}
		}

		clientTestCReceiveURL(t, together, "http://"+sc.host+"/", sc.lines...)
		for _, line := range sc.lines {
			clientTestCReceiveURL(t, apart, "http://"+sc.host+"/", line)
		}

		require.Equal(t, dump(apart), dump(together), "host %s, held %q, lines %q", sc.host, sc.held, sc.lines)
	}
}

// Test_CookieJar_FollowsTheSchemeThatAnswered checks that the jar goes by the
// scheme of the hop that answered, not of the URL a redirect chain started at.
func Test_CookieJar_FollowsTheSchemeThatAnswered(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		asked    string // the URL the caller requests
		answered string // the URL of the hop that answers after a redirect, empty without one
		stored   bool
	}{
		{name: "https", asked: "https://example.com/", stored: true},
		{name: "https in another case", asked: "hTTpS://example.com/", stored: true},
		{name: "plain HTTP", asked: "http://example.com/"},
		{
			name:  "plain HTTP redirected to https",
			asked: "http://example.com/", answered: "https://example.com/in", stored: true,
		},
		{name: "https answered over plain HTTP", asked: "https://example.com/", answered: "http://example.com/in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			client := New().SetCookieJar(jar)
			client.transport = &clientTestCStubTransport{
				do: func(_ *fasthttp.Request, resp *fasthttp.Response) error {
					resp.Header.Add("Set-Cookie", "sid=1; Secure; Path=/")
					return nil
				},
				redirects: func(req *fasthttp.Request, resp *fasthttp.Response, _ *redirectOptions) error {
					req.SetRequestURI(tc.answered)
					resp.Header.Add("Set-Cookie", "sid=1; Secure; Path=/")
					return nil
				},
			}

			cfg := Config{}
			if tc.answered != "" {
				cfg.MaxRedirects = 1
			}
			resp, err := client.Get(tc.asked, cfg)
			require.NoError(t, err)
			resp.Close()

			pairs := clientTestCPairs(jar.Get(clientTestCURI(t, "https://example.com/")))
			if tc.stored {
				require.Equal(t, []string{"sid=1"}, pairs)
			} else {
				require.Empty(t, pairs)
			}
		})
	}
}

func Test_CookieJar_CookieName(t *testing.T) {
	t.Parallel()
	// cookieHeader is what a request to url carries once the application has set
	// its own "session" cookie on top of the jar's, as parserRequestHeader does.
	cookieHeader := func(t *testing.T, jar *CookieJar, url string) string {
		t.Helper()

		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)
		req.SetRequestURI(url)
		jar.dumpCookiesToReq(req)
		req.Header.SetCookie("session", "real")
		return string(req.Header.Peek(fasthttp.HeaderCookie))
	}

	for _, setCookie := range []string{
		"=session=evil; Domain=example.com; Path=/",
		" =session=evil; Domain=example.com; Path=/",
		"\t=session=evil; Domain=example.com; Path=/",
		"=session=evil",
		"session\t=evil; Domain=example.com; Path=/",
		"session \t =evil; Domain=example.com; Path=/",
		"evil; Domain=example.com; Path=/",
	} {
		t.Run(fmt.Sprintf("response %q", setCookie), func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			clientTestCReceive(jar, "evil.example.com", "/", setCookie)

			require.Equal(t, "session=real", cookieHeader(t, jar, "http://evil.example.com/"))
			require.Equal(t, "session=real", cookieHeader(t, jar, "http://api.example.com/"))
		})
	}

	for _, kv := range [][2]string{
		{"", "session=evil"},
		{" ", "session=evil"},
		{"\t", "session=evil"},
		{"session\t", "evil"},
		{" session", "evil"},
		{"session;", "evil"},
	} {
		t.Run(fmt.Sprintf("set %q", kv[0]), func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			jar.SetKeyValue("example.com", kv[0], kv[1])

			require.Equal(t, "session=real", cookieHeader(t, jar, "http://example.com/"))
		})
	}

	t.Run("trimmed name replaces the stored cookie", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)
		jar.SetKeyValue("example.com", "k", "old")
		clientTestCReceive(jar, "example.com", "/", "k\t=new; Path=/")

		require.Equal(t, "k=new; session=real", cookieHeader(t, jar, "http://example.com/"))
	})

	t.Run("caller's cookie is left alone", func(t *testing.T) {
		t.Parallel()
		jar := clientTestCJar(t)
		c := clientTestCCookie(t, "k\t", "v")
		jar.SetByHost([]byte("example.com"), c)

		require.Equal(t, "k\t", string(c.Key()))
		require.Equal(t, "k=v; session=real", cookieHeader(t, jar, "http://example.com/"))
	})
}

// Test_CookieJar_NormalizedHostPaths checks that explicit and response cookies
// share a scope across host case, port changes, and IPv6 brackets.
func Test_CookieJar_NormalizedHostPaths(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"EXAMPLE.com:443", "Example.COM"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			jar.SetByHost([]byte(host), clientTestCCookie(t, "manual", "one"))
			clientTestCReceive(jar, host, "/", "response=two; Path=/")
			got := jar.getByHostAndPath([]byte("eXAMPLE.COM:8080"), []byte("/"), false)
			require.ElementsMatch(t, []string{"manual=one", "response=two"}, clientTestCPairs(got))
		})
	}
	for _, tc := range []struct {
		setHost string
		getHost string
	}{
		{setHost: "[::1]:8080", getHost: "[::1]"},
		{setHost: "[::1]", getHost: "[::1]:8080"},
		{setHost: "[::1]:8080", getHost: "::1"},
		{setHost: "[2001:DB8::1]:443", getHost: "[2001:db8::1]"},
		{setHost: "[0:0:0:0:0:0:0:1]:8080", getHost: "[::1]"},
		{setHost: "[2001:db8:0:0:0:0:0:1]:443", getHost: "[2001:db8::1]"},
		{setHost: "[::ffff:127.0.0.1]:8080", getHost: "[::ffff:7f00:1]"},
	} {
		t.Run(tc.setHost+"->"+tc.getHost, func(t *testing.T) {
			t.Parallel()
			jar := clientTestCJar(t)
			jar.SetByHost([]byte(tc.setHost), clientTestCCookie(t, "manual", "one"))
			clientTestCReceive(jar, tc.setHost, "/", "response=two; Path=/")
			got := jar.getByHostAndPath([]byte(tc.getHost), []byte("/"), false)
			require.ElementsMatch(t, []string{"manual=one", "response=two"}, clientTestCPairs(got))
		})
	}
}

// Test_CookieJar_ScopeLenIsBounded checks that the jar stores no cookie that
// would hold a copy of a host or of a default-path longer than 1024 bytes.
func Test_CookieJar_ScopeLenIsBounded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		setCookie string
		dirSuffix string
		hostLen   int
		dirLen    int
		stored    int
	}{
		{name: "path at the limit", setCookie: "a=1", hostLen: 8, dirLen: 1024, stored: 1},
		{name: "path past the limit", setCookie: "a=1", hostLen: 8, dirLen: 1025},
		{name: "path past the limit, relative Path", setCookie: "a=1; Path=x", hostLen: 8, dirLen: 1025},
		{name: "path past the limit, semicolon", setCookie: "a=1", dirSuffix: ";", hostLen: 8, dirLen: 1025},
		{name: "path past the limit, own Path", setCookie: "a=1; Path=/", hostLen: 8, dirLen: 1025, stored: 1},
		{name: "host at the limit", setCookie: "a=1", hostLen: 1024, dirLen: 2, stored: 1},
		{name: "host past the limit", setCookie: "a=1; Path=/", hostLen: 1025, dirLen: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			host := strings.Repeat("h", tc.hostLen)
			path := "/" + strings.Repeat("a", tc.dirLen-1-len(tc.dirSuffix)) + tc.dirSuffix + "/x"

			received := clientTestCJar(t)
			clientTestCReceive(received, host, path, tc.setCookie)
			require.Len(t, received.hostCookies[host], tc.stored, "from a response")

			cookie := clientTestCCookie(t, "", "")
			require.NoError(t, cookie.Parse(tc.setCookie))
			set := clientTestCJar(t)
			set.Set(clientTestCURI(t, "http://"+host+path), cookie)
			require.Len(t, set.hostCookies[host], tc.stored, "from Set")
		})
	}
}

// Every stored cookie has the name the response sets, so each of its lines is compared with all of them.
func Test_CookieJar_BoundsSecureChecksPerResponse(t *testing.T) {
	t.Parallel()
	const keys, lines = maxCookieJarHosts - 1, 10
	jar := clientTestCJar(t)
	jar.hadSecure = true
	jar.hostCookies = make(map[string][]storedCookie, keys)
	for i := range keys {
		cookies := make([]storedCookie, maxCookiesPerHost)
		for j := range cookies {
			c := fasthttp.AcquireCookie()
			c.SetKey("c")
			c.SetPath("/held/" + strconv.Itoa(j))
			c.SetSecure(true)
			cookies[j] = storedCookie{cookie: c}
		}
		jar.hostCookies["h"+strconv.Itoa(i)+".example.com"] = cookies
	}

	setCookies := make([]string, lines)
	for i := range setCookies {
		setCookies[i] = "c=1; Domain=example.com; Path=/new/" + strconv.Itoa(i)
	}
	clientTestCReceiveURL(t, jar, "http://www.example.com/", setCookies...)

	stored := len(jar.hostCookies["example.com"])
	require.Positive(t, stored, "the first lines are within the bound")
	require.Less(t, stored, lines)

	clientTestCReceiveURL(t, jar, "http://www.example.com/", "c=1; Domain=example.com; Path=/next")
	require.Len(t, jar.hostCookies["example.com"], stored+1, "the bound is per response")
}
