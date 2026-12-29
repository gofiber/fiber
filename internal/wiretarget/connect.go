package wiretarget

import (
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3/internal/ipv6host"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// SetConnectHost makes the authority a CONNECT request names in its request line the host of the request: it is the
// authority of the target URI, whatever the Host header says (RFC 9112 Section 3.3). A target that is no authority,
// such as the path of a net/rpc client, leaves the Host header in place.
func SetConnectHost(fctx *fasthttp.RequestCtx) {
	if target := fctx.Request.Header.RequestURI(); isAuthority(utils.UnsafeString(target)) {
		fctx.Request.URI().SetHostBytes(target)
	}
}

// ConnectPortMissing reports whether target, that of a CONNECT request, is an authority without a port from 1 to 65535,
// which a server MUST reject (RFC 9110 Section 9.3.6). A target that is no authority is a path, see SetConnectHost.
func ConnectPortMissing(target string) bool {
	var port string
	if literal, isLiteral := strings.CutPrefix(target, "["); isLiteral {
		addr, rest, _ := strings.Cut(literal, "]")
		if _, ok := ipv6host.Parse(addr); !ok || strings.IndexByte(rest, '/') >= 0 {
			return false
		}
		var ok bool
		if port, ok = strings.CutPrefix(rest, ":"); !ok {
			return true
		}
	} else {
		if !isAuthority(target) {
			return false
		}
		_, port, _ = strings.Cut(target, ":")
	}
	n, err := strconv.ParseUint(port, 10, 16)
	return err != nil || n == 0
}
