package filecompress

import (
	"cmp"
	"errors"
	"fmt"
	"io"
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

// disk opens the files that a file server of fasthttp serves, from the disk or from the fs.FS that the app gave it.
type disk struct {
	fsys       fs.FS    // of the app, nil for the disk
	root       string   // empty when the names are whole paths
	indexNames []string // of the file that is sent for a directory
	isFile     bool     // root is the one file that is served, and its copies lie beside it
	confined   bool     // no symbolic link leads out of root
}

// newDisk returns the disk of the file server that files configures. It finds the root the way fasthttp does: a
// relative one is in the working directory of this moment, and nothing is outside a whole volume.
func newDisk(files *fasthttp.FS) *disk {
	if files.FS != nil {
		return &disk{fsys: files.FS, indexNames: files.IndexNames}
	}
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
func (d *disk) open(name string) (fs.File, error) {
	if d.fsys != nil {
		return d.fsys.Open(cmp.Or(name, ".")) //nolint:wrapcheck // the *fs.PathError that fs.FS asks for
	}
	var (
		file *os.File
		err  error
	)
	if d.confined {
		file, err = os.OpenInRoot(d.root, cmp.Or(filepath.FromSlash(name), "."))
	} else {
		file, err = os.Open(d.path(name))
	}
	if err != nil {
		return nil, err //nolint:wrapcheck // as above, and not the nil *os.File, which is no nil fs.File
	}
	return file, nil
}

// Stat implements fs.StatFS.
func (d *disk) Stat(name string) (fs.FileInfo, error) {
	if d.fsys != nil {
		return fs.Stat(d.fsys, cmp.Or(name, ".")) //nolint:wrapcheck // as above
	}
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

// ReadDir implements fs.ReadDirFS, since an fs.FS may list a directory itself and not through the directory it opens.
func (d *disk) ReadDir(name string) ([]fs.DirEntry, error) {
	if d.fsys != nil {
		return fs.ReadDir(d.fsys, cmp.Or(name, ".")) //nolint:wrapcheck // as above
	}
	return fs.ReadDir(opener(d.open), name) //nolint:wrapcheck // as above
}

// opener is the fs.FS of a function that opens its files.
type opener func(name string) (fs.File, error)

// Open implements fs.FS.
func (o opener) Open(name string) (fs.File, error) { return o(name) }

// openServed opens the file that the file server sends for the path of a request, which is the index of a directory
// if it names one. It returns an error if there is none, as for a directory that the server lists.
func (d *disk) openServed(request string) (fs.File, fs.FileInfo, error) {
	name := strings.TrimSuffix(strings.TrimPrefix(request, "/"), "/")
	file, info, err := d.openFile(name)
	if err == nil && len(request) > 1 && strings.HasSuffix(request, "/") {
		// The directory that was listed has become a file.
		return nil, nil, errors.Join(fs.ErrNotExist, file.Close())
	}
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

func (d *disk) openFile(name string) (fs.File, fs.FileInfo, error) {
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

// sought reads a file of an fs.FS that has no ReadAt. One that cannot seek is not read, and goes out as it is stored.
type sought struct{ fs.File }

// ReadAt implements io.ReaderAt, for one reader at a time.
func (s sought) ReadAt(p []byte, off int64) (int, error) {
	seeker, ok := s.File.(io.Seeker)
	if !ok {
		return 0, errors.ErrUnsupported
	}
	if _, err := seeker.Seek(off, io.SeekStart); err != nil {
		return 0, fmt.Errorf("filecompress: %w", err)
	}
	return io.ReadFull(s.File, p) //nolint:wrapcheck // the io.EOF of an io.ReaderAt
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
	if !isCopy(name, s.suffixes) {
		// The file server asks for the file to compress it. Told that there is none, it tries the next index name.
		info, err := s.Stat(name)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, &fs.PathError{Op: "open", Path: name, Err: errNoSibling}
		}
	}
	return s.open(name)
}

// isCopy reports whether name is one that the app gives a copy.
func isCopy(name string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}
