// Package utils is a stub with the part of github.com/gofiber/utils/v2 that
// the tests use. The bodies follow the real ones, because the analyzer reads them.
package utils

import "github.com/gofiber/utils/v2/internal/unsafeconv"

type byteSeq interface {
	~string | ~[]byte
}

func UnsafeString(b []byte) string {
	return unsafeconv.UnsafeString(b)
}

func UnsafeBytes(s string) []byte {
	return unsafeconv.UnsafeBytes(s)
}

func CopyString(s string) string {
	return string(UnsafeBytes(s))
}

func CopyBytes(b []byte) []byte {
	tmp := make([]byte, len(b))
	copy(tmp, b)
	return tmp
}

func TrimSpace[S byteSeq](s S) S {
	i, j := 0, len(s)-1
	for ; i <= j && s[i] == ' '; i++ {
	}
	for ; i < j && s[j] == ' '; j-- {
	}
	return s[i : j+1]
}
