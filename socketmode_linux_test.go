package fiber

import (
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
	ln, err := listenUnix(sock, nil, 0o600)
	require.NoError(t, err)
	defer func() { require.NoError(t, ln.Close()) }()

	info, err := os.Stat(sock)
	require.NoError(t, err)
	require.Zero(t, info.Mode().Perm()&^0o600)
}
