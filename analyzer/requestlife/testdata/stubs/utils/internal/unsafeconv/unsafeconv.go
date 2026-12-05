// Package unsafeconv mirrors the conversions of github.com/gofiber/utils/v2.
package unsafeconv

import "unsafe"

func UnsafeString(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}

func UnsafeBytes(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s))
}
