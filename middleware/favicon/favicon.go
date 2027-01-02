package favicon

import (
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/internal/errorreplay"
	"github.com/gofiber/fiber/v3/internal/fieldname"
)

const (
	fPath  = "/favicon.ico"
	hType  = "image/x-icon"
	hAllow = "GET, HEAD, OPTIONS"
	hZero  = "0"
)

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	cfg := configDefault(config...)
	if cfg.ContentType != "" {
		validateContentType(cfg.ContentType)
	}

	// Load iconData if provided
	var (
		err           error
		iconData      []byte
		iconLenHeader string
		iconLen       int
		f             fs.File
	)
	if cfg.Data != nil {
		if int64(len(cfg.Data)) > cfg.MaxBytes {
			panic(fmt.Errorf("favicon: data size exceeds max bytes %d", cfg.MaxBytes))
		}
		// use the provided favicon data
		iconData = cfg.Data
		iconLenHeader = strconv.Itoa(len(cfg.Data))
		iconLen = len(cfg.Data)
	} else if cfg.File != "" {
		// read from configured filesystem if present
		if cfg.FileSystem != nil {
			f, err = cfg.FileSystem.Open(cfg.File)
			if err != nil {
				panic(err)
			}
			defer func() {
				_ = f.Close() //nolint:errcheck // not needed
			}()
			if iconData, err = readLimited(f, cfg.MaxBytes); err != nil {
				panic(err)
			}
		} else {
			f, err = os.Open(cfg.File)
			if err != nil {
				panic(err)
			}
			defer func() {
				_ = f.Close() //nolint:errcheck // not needed
			}()
			if iconData, err = readLimited(f, cfg.MaxBytes); err != nil {
				panic(err)
			}
		}

		iconLenHeader = strconv.Itoa(len(iconData))
		iconLen = len(iconData)
	}
	// All requests share this memory. A middleware that appends to the body finds no room behind it, and gets a copy.
	iconData = slices.Clip(iconData)
	iconType := contentType(&cfg, iconData)

	// Return new handler
	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// Only respond to favicon requests. A refused request's error handler keeps the headers set here.
		if c.Path() != cfg.URL || errorreplay.Active(c.RequestCtx()) {
			return c.Next()
		}

		// Only allow GET, HEAD and OPTIONS requests
		if c.Method() != fiber.MethodGet && c.Method() != fiber.MethodHead {
			if c.Method() != fiber.MethodOptions {
				c.Status(fiber.StatusMethodNotAllowed)
			} else {
				c.Status(fiber.StatusOK)
			}
			c.Set(fiber.HeaderAllow, hAllow)
			c.Set(fiber.HeaderContentLength, hZero)
			return nil
		}

		// Serve cached favicon
		if iconLen > 0 {
			c.Set(fiber.HeaderContentLength, iconLenHeader)
			c.Set(fiber.HeaderContentType, iconType)
			if !fieldname.Has(&c.RequestCtx().Response.Header, fiber.HeaderCacheControl) {
				c.Set(fiber.HeaderCacheControl, cfg.CacheControl)
			}
			return c.Status(fiber.StatusOK).Send(iconData)
		}

		return c.SendStatus(fiber.StatusNoContent)
	}
}

// validateContentType panics unless contentType is a media type: a type and a subtype, with
// optional parameters. mime.ParseMediaType alone also accepts a lone token such as "svg".
func validateContentType(contentType string) {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		panic(fmt.Errorf("favicon: invalid ContentType %q: %w", contentType, err))
	}
	if !strings.Contains(mediaType, "/") {
		panic(fmt.Errorf("favicon: invalid ContentType %q: no subtype", contentType))
	}
}

// contentType returns the Content-Type the icon is served with: ContentType when set, else
// the first image type named by File's extension (for an icon read from File), by the bytes
// of a raster image, or by URL's extension, else image/x-icon. Content sniffing never reports
// SVG, so an SVG icon is labeled by an extension or by ContentType.
func contentType(cfg *Config, icon []byte) string {
	if cfg.ContentType != "" {
		return cfg.ContentType
	}
	if cfg.Data == nil && cfg.File != "" {
		if mediaType := imageType(filepath.Ext(cfg.File)); mediaType != "" {
			return mediaType
		}
	}
	if mediaType := http.DetectContentType(icon); strings.HasPrefix(mediaType, "image/") {
		return mediaType
	}
	if mediaType := imageType(path.Ext(cfg.URL)); mediaType != "" {
		return mediaType
	}
	return hType
}

// imageType returns the media type the extension names when it is an image type, or "".
// ".svgz" names none: it is gzip-compressed SVG, which would need a Content-Encoding.
func imageType(ext string) string {
	if utils.EqualFold(ext, ".svgz") {
		return ""
	}
	if mediaType := utils.GetMIME(ext); strings.HasPrefix(mediaType, "image/") {
		return mediaType
	}
	return ""
}

func readLimited(reader io.Reader, maxBytes int64) ([]byte, error) {
	// One byte past the limit tells a too-large file apart, without overflowing.
	limit := maxBytes
	if limit < math.MaxInt64 {
		limit++
	}
	data, err := io.ReadAll(io.LimitReader(reader, limit))
	if err != nil {
		return nil, fmt.Errorf("favicon: read limited: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("favicon: file size exceeds max bytes %d", maxBytes)
	}
	return data, nil
}
