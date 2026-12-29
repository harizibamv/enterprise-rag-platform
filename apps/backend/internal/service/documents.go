package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/errs"
	"enterprise-rag-platform/backend/internal/lib/blob"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
)

const uploadSource = "upload"

type Documents struct {
	db    *database.Database
	blobs blob.Store
}

func NewDocuments(db *database.Database, blobs blob.Store) *Documents {
	return &Documents{db: db, blobs: blobs}
}

type Upload struct {
	Title    string
	Filename string
	ACL      model.ACL
	Content  io.ReadSeeker
}

type UploadResult struct {
	DocumentID uuid.UUID `json:"document_id"`
	Version    int       `json:"version"`
	// Unchanged is true when the content equals the newest version, so no version was created.
	Unchanged bool `json:"unchanged,omitempty"`
}

// CleanFilename keeps a display name only. It is never used as a path.
func CleanFilename(name string) string {
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, name)
	if r := []rune(name); len(r) > 200 {
		name = string(r[len(r)-200:])
	}
	if name == "." || name == "/" || name == "" {
		return "file"
	}
	return name
}

func hashContent(r io.ReadSeeker) (sum []byte, size int64, err error) {
	h := sha256.New()
	if size, err = io.Copy(h, r); err != nil {
		return nil, 0, fmt.Errorf("read content: %w", err)
	}
	if _, err = r.Seek(0, io.SeekStart); err != nil {
		return nil, 0, fmt.Errorf("rewind content: %w", err)
	}
	return h.Sum(nil), size, nil
}

// resolveACL validates a permission list. Callers must keep access themselves, so that nobody
// can create a document that no one can manage, or label it above their own clearance.
func resolveACL(ctx context.Context, tx pgx.Tx, u model.User, acl *model.ACL) (int64, error) {
	if !acl.Normalise() {
		return 0, errs.BadRequest("INVALID_ACL", "Principals must be org:all, grp:<id> or usr:<uuid>")
	}
	if !acl.Allows(u) {
		return 0, errs.BadRequest("INVALID_ACL", "You must keep access: include a principal of yours and stay within your clearance")
	}
	unknown, err := repository.UnknownPrincipals(ctx, tx, u.TenantID, acl.Principals)
	if err != nil {
		return 0, err
	}
	if len(unknown) > 0 {
		return 0, errs.BadRequest("INVALID_ACL", "Some principals do not exist")
	}
	return repository.EnsureACLSet(ctx, tx, u.TenantID, acl.Principals)
}

// store writes the bytes before the transaction, and returns a function that removes them if it fails.
func (s *Documents) store(ctx context.Context, tenant, document uuid.UUID, r io.Reader) (key string, undo func(), err error) {
	key = fmt.Sprintf("%s/%s/%s", tenant, document, NewID())
	if err := s.blobs.Put(ctx, key, r); err != nil {
		return "", nil, fmt.Errorf("store content: %w", err)
	}
	// If this fails too, reconciliation removes blobs that no version refers to.
	return key, func() { _ = s.blobs.Delete(context.WithoutCancel(ctx), key) }, nil
}

func (s *Documents) Create(ctx context.Context, u model.User, key string, up Upload) (UploadResult, error) {
	sum, size, err := hashContent(up.Content)
	if err != nil {
		return UploadResult{}, err
	}
	if size == 0 {
		return UploadResult{}, errs.BadRequest("EMPTY_FILE", "The file is empty")
	}
	up.ACL.Normalise()
	fingerprint, err := json.Marshal([]any{up.Title, up.Filename, up.ACL, sum})
	if err != nil {
		return UploadResult{}, err
	}
	requestHash := sha256.Sum256(fingerprint)

	res := UploadResult{DocumentID: NewID()}
	blobKey, undo, err := s.store(ctx, u.TenantID, res.DocumentID, up.Content)
	if err != nil {
		return UploadResult{}, err
	}
	replayed := false
	err = s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		stored, err := repository.ClaimIdempotencyKey(ctx, tx, u, key, requestHash[:])
		if errors.Is(err, repository.ErrKeyReused) {
			return errs.Conflict("IDEMPOTENCY_KEY_REUSED", "This Idempotency-Key was used for a different request")
		}
		if err != nil {
			return err
		}
		if stored != nil {
			replayed = true
			return json.Unmarshal(stored, &res)
		}
		set, err := resolveACL(ctx, tx, u, &up.ACL)
		if err != nil {
			return err
		}
		source, err := repository.EnsureSource(ctx, tx, u.TenantID, NewID(), "upload", uploadSource)
		if err != nil {
			return err
		}
		if err := repository.InsertDocument(ctx, tx, u.TenantID, repository.NewDocument{
			ID: res.DocumentID, Source: source, SourceItem: res.DocumentID.String(), Title: up.Title,
			ACLSet: set, Classification: up.ACL.Classification, CreatedBy: &u.ID,
		}); err != nil {
			return err
		}
		if res.Version, err = repository.AddVersion(ctx, tx, u.TenantID, repository.NewVersion{
			Document: res.DocumentID, Hash: sum, BlobKey: blobKey, Filename: CleanFilename(up.Filename), Size: size,
		}); err != nil {
			return err
		}
		if err := repository.Audit(ctx, tx, u, NewID(), "document.create", res.DocumentID.String(), nil); err != nil {
			return err
		}
		body, err := json.Marshal(res)
		if err != nil {
			return err
		}
		return repository.SaveIdempotencyKey(ctx, tx, u, key, requestHash[:], body)
	})
	if err != nil || replayed {
		undo()
	}
	return res, err
}

// managed loads and locks a document that the user may read and manage: its creator, or an
// administrator who can read it. Administrators do not bypass document permissions.
func managed(ctx context.Context, tx pgx.Tx, u model.User, id uuid.UUID) error {
	sets, err := repository.ReadableACLSets(ctx, tx, u)
	if err != nil {
		return err
	}
	d, err := repository.ReadableDocument(ctx, tx, u, sets, id, true)
	if err != nil {
		return err
	}
	if u.Role != model.RoleAdmin && (d.CreatedBy == nil || *d.CreatedBy != u.ID) {
		return errs.Forbidden()
	}
	return nil
}

func (s *Documents) Replace(ctx context.Context, u model.User, id uuid.UUID, filename string, content io.ReadSeeker) (UploadResult, error) {
	sum, size, err := hashContent(content)
	if err != nil {
		return UploadResult{}, err
	}
	if size == 0 {
		return UploadResult{}, errs.BadRequest("EMPTY_FILE", "The file is empty")
	}
	// Refuse early, before storing bytes under someone else's document.
	if err := s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error { return managed(ctx, tx, u, id) }); err != nil {
		return UploadResult{}, err
	}
	key, undo, err := s.store(ctx, u.TenantID, id, content)
	if err != nil {
		return UploadResult{}, err
	}
	res := UploadResult{DocumentID: id}
	err = s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		if err := managed(ctx, tx, u, id); err != nil {
			return err
		}
		version, hash, state, err := repository.LatestHash(ctx, tx, u.TenantID, id)
		if err != nil {
			return err
		}
		if bytes.Equal(hash, sum) && state != model.StateFailed {
			res.Version, res.Unchanged = version, true
			return nil
		}
		if res.Version, err = repository.AddVersion(ctx, tx, u.TenantID, repository.NewVersion{
			Document: id, Hash: sum, BlobKey: key, Filename: CleanFilename(filename), Size: size,
		}); err != nil {
			return err
		}
		return repository.Audit(ctx, tx, u, NewID(), "document.update", id.String(), map[string]any{"version": res.Version})
	})
	if err != nil || res.Unchanged {
		undo()
	}
	return res, err
}

func (s *Documents) SetACL(ctx context.Context, u model.User, id uuid.UUID, acl model.ACL) error {
	return s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		if err := managed(ctx, tx, u, id); err != nil {
			return err
		}
		set, err := resolveACL(ctx, tx, u, &acl)
		if err != nil {
			return err
		}
		if err := repository.SetACL(ctx, tx, u.TenantID, id, set, acl.Classification); err != nil {
			return err
		}
		return repository.Audit(ctx, tx, u, NewID(), "document.set_acl", id.String(), map[string]any{"principals": acl.Principals, "classification": acl.Classification})
	})
}

func (s *Documents) Delete(ctx context.Context, u model.User, id uuid.UUID) error {
	return s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		if err := managed(ctx, tx, u, id); err != nil {
			return err
		}
		if err := repository.DeleteDocument(ctx, tx, u.TenantID, id); err != nil {
			return err
		}
		return repository.Audit(ctx, tx, u, NewID(), "document.delete", id.String(), nil)
	})
}

// readable runs fn with the ACL sets that the user may read.
func (s *Documents) readable(ctx context.Context, u model.User, fn func(pgx.Tx, []int64) error) error {
	return s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		sets, err := repository.ReadableACLSets(ctx, tx, u)
		if err != nil {
			return err
		}
		return fn(tx, sets)
	})
}

func (s *Documents) Get(ctx context.Context, u model.User, id uuid.UUID) (d model.Document, err error) {
	err = s.readable(ctx, u, func(tx pgx.Tx, sets []int64) (err error) {
		d, err = repository.ReadableDocument(ctx, tx, u, sets, id, false)
		return err
	})
	return d, err
}

func (s *Documents) List(ctx context.Context, u model.User, before uuid.UUID, limit int) (page model.Page[model.Document], err error) {
	err = s.readable(ctx, u, func(tx pgx.Tx, sets []int64) (err error) {
		page.Items, err = repository.ReadableDocuments(ctx, tx, u, sets, before, limit+1)
		return err
	})
	paginate(&page, limit, documentID)
	return page, err
}

func documentID(d model.Document) uuid.UUID { return d.ID }

// paginate cuts the extra row that shows whether another page exists.
func paginate[T any](page *model.Page[T], limit int, id func(T) uuid.UUID) {
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		page.NextCursor = id(page.Items[limit-1]).String()
	}
}

// Open returns an original file, so that a citation can be checked against its source.
func (s *Documents) Open(ctx context.Context, u model.User, id uuid.UUID, version int) (r io.ReadCloser, filename string, err error) {
	var key string
	err = s.readable(ctx, u, func(tx pgx.Tx, sets []int64) error {
		if _, err := repository.ReadableDocument(ctx, tx, u, sets, id, false); err != nil {
			return err
		}
		key, filename, err = repository.VersionBlob(ctx, tx, u.TenantID, id, version)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	r, err = s.blobs.Get(ctx, key)
	if errors.Is(err, blob.ErrNotFound) {
		return nil, "", errs.NotFound()
	}
	return r, filename, err
}
