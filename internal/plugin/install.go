package plugin

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ympons/hilo/internal/config"
)

// MaxArchiveSize bounds a plugin download and its extracted size.
var MaxArchiveSize int64 = 512 << 20

// Installer downloads and extracts declared plugins.
type Installer struct {
	Client *http.Client
	Getenv func(string) (string, bool)
}

// Install fetches d, verifies its sha256 and extracts it. It returns the
// plugin directory and whether anything was downloaded.
func (in *Installer) Install(ctx context.Context, d config.PluginDecl) (string, bool, error) {
	if d.Path != "" {
		return "", false, fmt.Errorf("plugin %s is loaded from a path and needs no install", d.Name)
	}
	sum, err := Checksum(d)
	if err != nil {
		return "", false, err
	}
	base, err := DataDir(in.Getenv)
	if err != nil {
		return "", false, err
	}
	dest := filepath.Join(base, d.Name, sum)
	if _, err := os.Stat(filepath.Join(dest, "hilo-plugin.yaml")); err == nil {
		return dest, false, nil
	}
	src, err := config.Expand(d.Source, config.Context{Vars: map[string]string{"os": runtime.GOOS, "arch": runtime.GOARCH}})
	if err != nil {
		return "", false, fmt.Errorf("plugin %s: source: %w", d.Name, err)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return "", false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".download-*")
	if err != nil {
		return "", false, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	got, err := in.fetch(ctx, src, tmp)
	if err != nil {
		return "", false, fmt.Errorf("plugin %s: %w", d.Name, err)
	}
	if got != sum {
		return "", false, fmt.Errorf("plugin %s: sha256 mismatch: got %s, want %s", d.Name, got, sum)
	}
	work, err := os.MkdirTemp(filepath.Dir(dest), ".extract-*")
	if err != nil {
		return "", false, err
	}
	defer os.RemoveAll(work)
	if err := extract(tmp, archiveName(src), work); err != nil {
		return "", false, fmt.Errorf("plugin %s: %w", d.Name, err)
	}
	if err := verifyLinks(work); err != nil {
		return "", false, fmt.Errorf("plugin %s: %w", d.Name, err)
	}
	m, err := ReadManifest(work)
	if err != nil {
		return "", false, fmt.Errorf("plugin %s: %w", d.Name, err)
	}
	if m.Name != d.Name {
		return "", false, fmt.Errorf("plugin %s: manifest names it %q", d.Name, m.Name)
	}
	if err := os.Rename(work, dest); err != nil {
		if _, serr := os.Stat(filepath.Join(dest, "hilo-plugin.yaml")); serr == nil {
			return dest, false, nil
		}
		return "", false, err
	}
	return dest, true, nil
}

func archiveName(src string) string {
	if u, err := url.Parse(src); err == nil {
		return path.Base(u.Path)
	}
	return path.Base(src)
}

func (in *Installer) fetch(ctx context.Context, src string, dst *os.File) (string, error) {
	u, err := url.Parse(src)
	if err != nil {
		return "", err
	}
	var body io.ReadCloser
	switch u.Scheme {
	case "file":
		f, err := os.Open(filepath.FromSlash(u.Path))
		if err != nil {
			return "", err
		}
		body = f
	case "https":
		c := in.Client
		if c == nil {
			c = &http.Client{Timeout: 5 * time.Minute}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return "", err
		}
		res, err := c.Do(req)
		if err != nil {
			return "", err
		}
		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			return "", fmt.Errorf("GET %s: %s", src, res.Status)
		}
		body = res.Body
	default:
		return "", fmt.Errorf("unsupported source scheme %q", u.Scheme)
	}
	defer body.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(body, MaxArchiveSize+1))
	if err != nil {
		return "", err
	}
	if n > MaxArchiveSize {
		return "", fmt.Errorf("download exceeds %d bytes", MaxArchiveSize)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func extract(f *os.File, name, dest string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	switch {
	case strings.HasSuffix(name, ".tar.gz"), strings.HasSuffix(name, ".tgz"):
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		return extractTar(tar.NewReader(gz), dest)
	case strings.HasSuffix(name, ".zip"):
		st, err := f.Stat()
		if err != nil {
			return err
		}
		zr, err := zip.NewReader(f, st.Size())
		if err != nil {
			return err
		}
		return extractZip(zr, dest)
	}
	return fmt.Errorf("unsupported archive %s: want .tar.gz, .tgz or .zip", name)
}

type budget struct{ left int64 }

func (b *budget) copy(dst io.Writer, src io.Reader) error {
	n, err := io.Copy(dst, io.LimitReader(src, b.left+1))
	b.left -= n
	if b.left < 0 {
		return fmt.Errorf("archive expands beyond %d bytes", MaxArchiveSize)
	}
	return err
}

// safePath maps an archive entry name to a path inside dest.
func safePath(dest, name string) (string, error) {
	clean := path.Clean(strings.ReplaceAll(name, "\\", "/"))
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(name, "\x00") {
		return "", fmt.Errorf("unsafe path %q in archive", name)
	}
	if clean == "." {
		return dest, nil
	}
	return filepath.Join(dest, filepath.FromSlash(clean)), nil
}

func checkLink(dest, at, target string) error {
	if path.IsAbs(target) || filepath.IsAbs(target) {
		return fmt.Errorf("link %s points to absolute path %s", at, target)
	}
	resolved := filepath.Join(filepath.Dir(at), filepath.FromSlash(target))
	r, err := filepath.Rel(dest, resolved)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return fmt.Errorf("link %s points outside the plugin directory", at)
	}
	return nil
}

// verifyLinks resolves every link under dest and rejects any that ends
// outside it or nowhere.
func verifyLinks(dest string) error {
	root, err := filepath.EvalSymlinks(dest)
	if err != nil {
		return err
	}
	return filepath.WalkDir(dest, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.Type()&os.ModeSymlink == 0 {
			return err
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			return fmt.Errorf("link %s: %w", p, err)
		}
		r, err := filepath.Rel(root, real)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return fmt.Errorf("link %s points outside the plugin directory", p)
		}
		return nil
	})
}

// ensureParent creates p's parent one directory at a time and rejects
// any that is a link, so nothing is created outside dest.
func ensureParent(dest, p string) error {
	rel, err := filepath.Rel(dest, filepath.Dir(p))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("unsafe path %s in archive", p)
	}
	if rel == "." {
		return nil
	}
	d := dest
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		d = filepath.Join(d, part)
		st, err := os.Lstat(d)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := os.Mkdir(d, 0o750); err != nil {
				return err
			}
		case err != nil:
			return err
		case st.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("archive writes through link %s", d)
		case !st.IsDir():
			return fmt.Errorf("archive writes under file %s", d)
		}
	}
	return nil
}

func writeFile(dest, p string, mode os.FileMode, r io.Reader, b *budget) error {
	if err := ensureParent(dest, p); err != nil {
		return err
	}
	perm := os.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if err := b.copy(out, r); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func extractTar(tr *tar.Reader, dest string) error {
	b := &budget{left: MaxArchiveSize}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		p, err := safePath(dest, h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := ensureParent(dest, filepath.Join(p, "x")); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := writeFile(dest, p, h.FileInfo().Mode(), tr, b); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := checkLink(dest, p, h.Linkname); err != nil {
				return err
			}
			if err := ensureParent(dest, p); err != nil {
				return err
			}
			if err := os.Symlink(h.Linkname, p); err != nil {
				return err
			}
		case tar.TypeXGlobalHeader:
		default:
			return fmt.Errorf("unsupported entry %s of type %q in archive", h.Name, h.Typeflag)
		}
	}
}

func extractZip(zr *zip.Reader, dest string) error {
	b := &budget{left: MaxArchiveSize}
	for _, f := range zr.File {
		p, err := safePath(dest, f.Name)
		if err != nil {
			return err
		}
		mode := f.Mode()
		switch {
		case mode.IsDir():
			if err := ensureParent(dest, filepath.Join(p, "x")); err != nil {
				return err
			}
		case mode&os.ModeSymlink != 0:
			rc, err := f.Open()
			if err != nil {
				return err
			}
			var target bytes.Buffer
			err = (&budget{left: 4096}).copy(&target, rc)
			rc.Close()
			if err != nil {
				return err
			}
			if err := checkLink(dest, p, target.String()); err != nil {
				return err
			}
			if err := ensureParent(dest, p); err != nil {
				return err
			}
			if err := os.Symlink(target.String(), p); err != nil {
				return err
			}
		case mode.IsRegular():
			rc, err := f.Open()
			if err != nil {
				return err
			}
			err = writeFile(dest, p, mode, rc, b)
			rc.Close()
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported entry %s in archive", f.Name)
		}
	}
	return nil
}
