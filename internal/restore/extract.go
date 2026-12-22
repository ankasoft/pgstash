package restore

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"

	"github.com/ankasoft/pgstash/internal/pg"
)

// extractor unpacks archives into one directory and can't write outside it.
type extractor struct {
	root  *os.Root
	owner *pg.Owner // nil to keep the current user
	buf   []byte
}

func newExtractor(dir string, owner *pg.Owner) (*extractor, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &extractor{root: root, owner: owner, buf: make([]byte, 1<<20)}, nil
}

func (x *extractor) close() { x.root.Close() }

func (x *extractor) own(name string) error {
	if x.owner == nil {
		return nil
	}
	return x.root.Lchown(name, x.owner.UID, x.owner.GID)
}

func (x *extractor) mkdir(name string, mode os.FileMode) error {
	if name == "." {
		return nil
	}
	if fi, err := x.root.Lstat(name); err == nil {
		if fi.IsDir() {
			return nil
		}
		return fmt.Errorf("%s exists and is not a directory", name)
	}
	if err := x.mkdir(path.Dir(name), 0o700); err != nil {
		return err
	}
	if err := x.root.Mkdir(name, mode); err != nil {
		return err
	}
	return x.own(name)
}

func (x *extractor) file(name string, mode os.FileMode, r io.Reader) error {
	if err := x.mkdir(path.Dir(name), 0o700); err != nil {
		return err
	}
	f, err := x.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(struct{ io.Writer }{f}, r, x.buf)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return x.own(name)
}

// unpack decompresses r, whose format is given by a file name extension.
func unpack(r io.Reader, ext string, fn func(io.Reader) error) error {
	var d io.Reader
	switch ext {
	case ".zst":
		z, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(256<<20))
		if err != nil {
			return err
		}
		defer z.Close()
		d = z
	case ".gz":
		z, err := gzip.NewReader(r)
		if err != nil {
			return err
		}
		d = z
	case ".lz4":
		d = struct{ io.Reader }{lz4.NewReader(r)} // its WriteTo reports EOF as an error
	case ".tar":
		d = r
	default:
		return fmt.Errorf("unknown compression %q; a newer version of pgstash may support it", ext)
	}
	if err := fn(d); err != nil {
		return err
	}
	n, err := io.Copy(io.Discard, d)
	if err == nil && n > maxPadding {
		err = errors.New("unexpected data after the end of the archive")
	}
	return err
}

// maxPadding allows for the zero blocks tar programs add at the end.
const maxPadding = 1 << 20

// untar unpacks a compressed tar below prefix.
func (x *extractor) untar(prefix, ext string) func(io.Reader) error {
	return func(r io.Reader) error {
		return unpack(r, ext, func(r io.Reader) error {
			t := tar.NewReader(r)
			files := 0
			for {
				h, err := t.Next()
				if err == io.EOF {
					if files == 0 {
						return errors.New("the archive is empty")
					}
					return nil
				}
				if err != nil {
					return err
				}
				name := path.Clean(h.Name)
				if !filepath.IsLocal(name) {
					return fmt.Errorf("the archive contains an unsafe path %q", h.Name)
				}
				name = path.Join(prefix, name)
				mode := os.FileMode(h.Mode) & 0o750
				switch h.Typeflag {
				case tar.TypeDir:
					err = x.mkdir(name, mode)
				case tar.TypeReg:
					files++
					err = x.file(name, mode, t)
				default:
					err = fmt.Errorf("the archive contains %q, which is neither a file nor a directory", h.Name)
				}
				if err != nil {
					return err
				}
			}
		})
	}
}
