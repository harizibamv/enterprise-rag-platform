// Package service holds the business rules.
package service

import (
	"context"
	"errors"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/errs"
	"enterprise-rag-platform/backend/internal/lib/auth"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
)

// NewID returns a time-ordered ID.
func NewID() uuid.UUID { return uuid.Must(uuid.NewV7()) }

type Identity struct {
	db *database.Database
	// tenants maps an organisation to its fixed ID. Only known organisations are stored.
	tenants sync.Map
}

func NewIdentity(db *database.Database) *Identity { return &Identity{db: db} }

// Resolve turns a verified token into a user with current groups and clearance.
func (s *Identity) Resolve(ctx context.Context, id auth.Identity) (model.User, error) {
	tenant, err := s.tenant(ctx, id.Organisation)
	if err != nil {
		return model.User{}, err
	}
	var user model.User
	err = s.db.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		u, active, err := repository.LoadUser(ctx, tx, tenant, id.Subject)
		if errors.Is(err, pgx.ErrNoRows) {
			if err := repository.CreateUser(ctx, tx, tenant, NewID(), id.Subject); err != nil {
				return err
			}
			u, active, err = repository.LoadUser(ctx, tx, tenant, id.Subject)
		}
		if err != nil {
			return err
		}
		if !active {
			return errs.Forbidden()
		}
		user = u
		return nil
	})
	return user, err
}

func (s *Identity) tenant(ctx context.Context, organisation string) (uuid.UUID, error) {
	if id, ok := s.tenants.Load(organisation); ok {
		return id.(uuid.UUID), nil
	}
	var id uuid.UUID
	err := s.db.InSystem(ctx, func(tx pgx.Tx) (err error) {
		id, err = repository.TenantByExternalID(ctx, tx, organisation)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, errs.Forbidden()
	}
	if err != nil {
		return uuid.Nil, err
	}
	s.tenants.Store(organisation, id)
	return id, nil
}

// SetMember adds or removes a group member. Only administrators may call it.
func (s *Identity) SetMember(ctx context.Context, actor model.User, group string, member uuid.UUID, present bool) error {
	if actor.Role != model.RoleAdmin {
		return errs.Forbidden()
	}
	return s.db.InTenant(ctx, actor.TenantID, func(tx pgx.Tx) error {
		ok, err := repository.UserExists(ctx, tx, actor.TenantID, member)
		if err != nil {
			return err
		}
		if !ok {
			return errs.NotFound()
		}
		change, action := repository.AddMember, "group.add_member"
		if !present {
			change, action = repository.RemoveMember, "group.remove_member"
		}
		if err := change(ctx, tx, actor.TenantID, group, member); err != nil {
			return err
		}
		return repository.Audit(ctx, tx, actor, NewID(), action, "grp:"+group, map[string]any{"user_id": member})
	})
}
