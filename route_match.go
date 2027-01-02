package fiber

import (
	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3/internal/routematch"
)

func init() {
	routematch.SetLastParam(lastParamNow)
}

// lastParamNow implements routematch.LastParam.
func lastParamNow(ctx any) (string, bool) {
	c := settingsAccessor{}.defaultOf(ctx)
	if c == nil || c.route == nil || len(c.route.Params) == 0 {
		return "", false
	}
	var params [maxParams]string
	if !c.route.match(utils.UnsafeString(c.detectionPath), utils.UnsafeString(c.path), &params, c.slashes) {
		return "", false
	}
	return params[len(c.route.Params)-1], true
}
