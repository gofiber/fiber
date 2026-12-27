package fiber

import (
	"crypto/tls"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test_listenUnix_FileMode checks that the socket file is created without permissions that the mode leaves out, before
// createListener calls os.Chmod. It cannot fail under a umask that removes the same permissions, such as 077.
func Test_listenUnix_FileMode(t *testing.T) {
	t.Parallel()
	sock := filepath.Join(t.TempDir(), "fiber.sock")
	ln, err := listenUnix(sock, &tls.Config{Certificates: make([]tls.Certificate, 1)}, 0o600)
	require.NoError(t, err)
	defer func() { require.NoError(t, ln.Close()) }()

	info, err := os.Stat(sock)
	require.NoError(t, err)
	require.Zero(t, info.Mode().Perm()&^0o600)
}

// Test_listenUnix_Error checks that a start that fails reports the error of the net and tls packages.
func Test_listenUnix_Error(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, err := listenUnix(filepath.Join(dir, "fiber.sock"), &tls.Config{}, 0o600)
	require.ErrorContains(t, err, "tls: neither Certificates")
	require.NoFileExists(t, filepath.Join(dir, "fiber.sock"))

	_, err = listenUnix(filepath.Join(dir, "missing", "fiber.sock"), nil, 0o600)
	require.ErrorIs(t, err, os.ErrNotExist)
}
