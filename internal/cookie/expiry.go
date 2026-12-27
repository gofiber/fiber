package cookie

import (
	"bytes"

	"github.com/valyala/fasthttp"
)

// partitionedExpiry ends the line Res.ClearCookie expires a partitioned cookie with. The value in front of it is
// left out, as encryptcookie writes one.
var partitionedExpiry = []byte("; expires=Tue, 10 Nov 2009 23:00:00 GMT; path=/; secure; SameSite=None; Partitioned")

// DropPartitionedExpiry takes back the line ClearCookie expires the partitioned cookie name with. To be called before
// SetCookie, which replaces only the first line of a name: the one left behind it would delete the cookie being set,
// a partitioned one in every browser, any other in a browser that does not know Partitioned.
func DropPartitionedExpiry(header *fasthttp.ResponseHeader, name string) {
	found := false
	for key, line := range header.Cookies() {
		if bytes.HasSuffix(line, partitionedExpiry) && string(key) == name {
			found = true
			break
		}
	}
	if !found {
		return
	}

	// fasthttp deletes by name only, so the other lines of the name are added back.
	var others []string
	for key, line := range header.Cookies() {
		if string(key) == name && !bytes.HasSuffix(line, partitionedExpiry) {
			others = append(others, string(line))
		}
	}
	header.DelCookie(name)
	for _, line := range others {
		header.Add(fasthttp.HeaderSetCookie, line)
	}
}
