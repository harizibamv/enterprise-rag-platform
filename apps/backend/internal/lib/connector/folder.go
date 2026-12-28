package connector

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"enterprise-rag-platform/backend/internal/model"
)

const (
	aclFile = "_acl.yaml"
	// A file changed this recently is hashed again next time, because a second change can carry
	// the same modification time.
	settle = 3 * time.Second
)

// Folder reads <root>/<tenant>/. Each folder needs an _acl.yaml, or inherits it from its parent.
// It polls, because file events are unreliable across Windows and Docker mounts.
type Folder struct {
	Root    string
	MaxSize int64
	Now     func() time.Time

	mu     sync.Mutex
	hashes map[string]hashed
}

type hashed struct {
	size  int64
	mtime time.Time
	sum   []byte
}

func (f *Folder) Kind() string { return "folder" }
func (f *Folder) Name() string { return "watched-folder" }

type aclYAML struct {
	Principals     []string `yaml:"principals"`
	Classification *int16   `yaml:"classification"`
}

func (f *Folder) List(ctx context.Context, tenant string) (Listing, error) {
	out := Listing{Items: map[string]Item{}, Skipped: map[string]string{}}
	if tenant == "" || strings.ContainsAny(tenant, `/\:`) || strings.HasPrefix(tenant, ".") {
		return out, fmt.Errorf("tenant name cannot be used as a folder")
	}
	// os.Root refuses paths and symbolic links that lead outside.
	base, err := os.OpenRoot(f.Root)
	if err != nil {
		return out, err
	}
	defer func() { _ = base.Close() }()
	root, err := base.OpenRoot(tenant)
	if err != nil {
		return out, err
	}
	defer func() { _ = root.Close() }()

	acls := map[string]*model.ACL{} // nil means that no valid permission is known
	err = fs.WalkDir(root.FS(), ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.IsDir() {
			acls[p] = f.folderACL(root, p, acls[path.Dir(p)])
			return nil
		}
		if strings.HasPrefix(e.Name(), "_") || strings.HasPrefix(e.Name(), ".") {
			return nil
		}
		switch strings.ToLower(path.Ext(p)) {
		case ".md", ".markdown", ".txt", ".html", ".htm", ".docx", ".pdf":
		default:
			out.Skipped[p] = "unsupported_type"
			return nil
		}
		if !e.Type().IsRegular() {
			out.Skipped[p] = "not_a_file"
			return nil
		}
		acl := acls[path.Dir(p)]
		if acl == nil {
			out.Skipped[p] = "no_permissions"
			return nil
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // Deleted during the walk.
		}
		if err != nil {
			return err
		}
		if info.Size() > f.MaxSize || info.Size() == 0 {
			out.Skipped[p] = "bad_size"
			return nil
		}
		sum, err := f.hash(root, tenant, p, info)
		if err != nil {
			out.Skipped[p] = "unreadable" // For example, still being written.
			return nil                    //nolint:nilerr // one unreadable file is reported, and must not stop the listing
		}
		name := path.Base(p)
		out.Items[p] = Item{
			ID: p, Filename: name, Title: strings.TrimSuffix(name, path.Ext(name)), ACL: *acl, Hash: sum,
			Open: func() (io.ReadCloser, error) { return f.open(tenant, p) },
		}
		return nil
	})
	return out, err
}

func (f *Folder) open(tenant, p string) (io.ReadCloser, error) {
	root, err := os.OpenRoot(f.Root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.Open(tenant + "/" + p)
}

// folderACL returns nil for a broken file, so that a typing error hides documents and never
// opens them to everyone.
func (f *Folder) folderACL(root *os.Root, dir string, parent *model.ACL) *model.ACL {
	data, err := root.ReadFile(path.Join(dir, aclFile))
	if errors.Is(err, fs.ErrNotExist) {
		return parent
	}
	if err != nil {
		return nil
	}
	var y aclYAML
	if yaml.Unmarshal(data, &y) != nil || y.Classification == nil || *y.Classification < model.Public || *y.Classification > model.Restricted {
		return nil
	}
	acl := model.ACL{Principals: y.Principals, Classification: *y.Classification}
	if !acl.Normalise() {
		return nil
	}
	return &acl
}

func (f *Folder) hash(root *os.Root, tenant, p string, info fs.FileInfo) ([]byte, error) {
	key := tenant + "/" + p
	f.mu.Lock()
	known, ok := f.hashes[key]
	f.mu.Unlock()
	if ok && known.size == info.Size() && known.mtime.Equal(info.ModTime()) {
		return known.sum, nil
	}
	r, err := root.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(r, f.MaxSize+1)); err != nil {
		return nil, err
	}
	sum := h.Sum(nil)
	if f.Now().Sub(info.ModTime()) > settle {
		f.mu.Lock()
		if f.hashes == nil {
			f.hashes = map[string]hashed{}
		}
		f.hashes[key] = hashed{info.Size(), info.ModTime(), sum}
		f.mu.Unlock()
	}
	return sum, nil
}
