package filecompress

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/valyala/fasthttp"
)

var (
	// errDirectory is returned for a directory in place of a file.
	errDirectory = errors.New("filecompress: a directory")

	// errNoSibling refuses the files that siblings does not open.
	errNoSibling = errors.New("filecompress: not a compressed copy")
)

// disk opens the files that a file server of fasthttp serves.
type disk struct {
	root       string   // empty when the names are whole paths
	indexNames []string // of the file that is sent for a directory
	isFile     bool     // root is the one file that is served, and its copies lie beside it
	confined   bool     // no symbolic link leads out of root
}

// newDisk returns the disk of the file server that files configures. It finds the root the way fasthttp does: a
// relative one is in the working directory of this moment, and nothing is outside a whole volume.
func newDisk(files *fasthttp.FS) *disk {
	const separator = string(filepath.Separator)
	root := filepath.FromSlash(files.Root)
	if wd, err := os.Getwd(); err == nil && root != "" && !filepath.IsAbs(root) {
		root = wd + separator + root
	}
	root = strings.TrimRight(root, separator)
	info, err := os.Stat(root)
	isFile := err == nil && !info.IsDir()
	return &disk{
		root: root, indexNames: files.IndexNames, isFile: isFile,
		confined: !isFile && !files.AllowSymlinksOutsideRoot && root != filepath.VolumeName(root),
	}
}

// path returns the path on disk of name, which for a root that is a file is empty or starts with the name of the root:
// that of a copy goes on with its suffix.
func (d *disk) path(name string) string {
	name = filepath.FromSlash(name)
	if d.isFile {
		name = strings.TrimPrefix(name, filepath.Base(d.root))
	}
	if d.isFile || (d.root == "" && filepath.VolumeName(name) != "") {
		return d.root + name
	}
	return d.root + string(filepath.Separator) + name
}

// open opens the file or directory name.
func (d *disk) open(name string) (*os.File, error) {
	if d.confined {
		return os.OpenInRoot(d.root, cmp.Or(filepath.FromSlash(name), ".")) //nolint:wrapcheck // the *fs.PathError that fs.FS asks for
	}
	return os.Open(d.path(name)) //nolint:wrapcheck // as above
}

// Stat implements fs.StatFS.
func (d *disk) Stat(name string) (fs.FileInfo, error) {
	if !d.confined {
		return os.Stat(d.path(name)) //nolint:wrapcheck // as above
	}
	root, err := os.OpenRoot(d.root)
	if err != nil {
		return nil, err //nolint:wrapcheck // as above
	}
	info, err := root.Stat(cmp.Or(filepath.FromSlash(name), "."))
	return info, errors.Join(err, root.Close())
}

// openServed opens the file that the file server sends for the path of a request, which is the index of a directory
// if it names one. It returns an error if there is none, as for a directory that the server lists.
func (d *disk) openServed(request string) (*os.File, fs.FileInfo, error) {
	name := strings.TrimSuffix(strings.TrimPrefix(request, "/"), "/")
	file, info, err := d.openFile(name)
	if !errors.Is(err, errDirectory) {
		return file, info, err
	}
	for _, index := range d.indexNames {
		file, info, err = d.openFile(path.Join(name, index))
		if !errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	return file, info, err
}

func (d *disk) openFile(name string) (*os.File, fs.FileInfo, error) {
	file, err := d.open(name)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err == nil && info.IsDir() {
		err = errDirectory
	}
	if err != nil {
		return nil, nil, fmt.Errorf("filecompress: %w", errors.Join(err, file.Close()))
	}
	return file, info, nil
}

// siblings opens the compressed copies that the app put next to its files, and the directories, but no other file. The
// file server of fasthttp, run on it, finds the copy of a file or of the index of a directory, checks that it is not
// older than the file, and sends it under the type of the file. Run on the disk itself, it would delete an older copy
// and write one of its own. Here it can do neither, and it finds no file to compress.
type siblings struct {
	*disk
	suffixes []string
}

// Open implements fs.FS.
func (s *siblings) Open(name string) (fs.File, error) {
	if !s.isCopy(name) {
		// The file server asks for the file to compress it. Told that there is none, it tries the next index name.
		info, err := s.Stat(name)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, &fs.PathError{Op: "open", Path: name, Err: errNoSibling}
		}
	}
	file, err := s.open(name)
	if err != nil {
		return nil, err // not the nil *os.File, which is no nil fs.File
	}
	return file, nil
}

// isCopy reports whether name is one that the app gives a copy.
func (s *siblings) isCopy(name string) bool {
	for _, suffix := range s.suffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}
