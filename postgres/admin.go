package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	a "github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/postgres/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type pendingAuditSnapshot struct {
	bucket     *int
	token      string
	visibility string
	epoch      int64
}

type adminStore struct {
	tx               pgx.Tx
	q                *db.Queries
	pendingSnapshots []pendingAuditSnapshot
}

func adminError(e error) error {
	if e == nil {
		return nil
	}
	for _, known := range []error{a.ErrConflict, a.ErrNotFound, a.ErrForbidden, a.ErrInvalid, a.ErrSnapshotExpired, a.ErrUnavailable, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(e, known) {
			return e
		}
	}
	var pg *pgconn.PgError
	if errors.As(e, &pg) && pg.Code == "23505" {
		return a.ErrConflict
	}
	return a.ErrUnavailable
}

func (r *Repository) adminTransaction(ctx context.Context, write bool, fn func(a.Store) error) error {
	if r == nil || r.Pool == nil {
		return a.ErrUnavailable
	}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	if write {
		opts = pgx.TxOptions{IsoLevel: pgx.ReadCommitted}
	}
	tx, err := r.Pool.BeginTx(ctx, opts)
	if err != nil {
		return adminError(err)
	}
	defer tx.Rollback(context.Background())

	q := db.New(tx)
	// Serialize the permission check with all grant changes to prevent a revoked
	// delegator or concurrent grant from committing based on an obsolete decision.
	if write {
		if err := q.LockAdminWrite(ctx); err != nil {
			return adminError(err)
		}
	}
	store := &adminStore{tx: tx, q: q}
	if err := fn(store); err != nil {
		return adminError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return adminError(err)
	}
	// Persist visibility snapshots only after the read-only transaction commits and
	// releases its connection back to r.Pool, preventing connection-pool self-deadlock.
	for _, snap := range store.pendingSnapshots {
		if err := r.persistAuditSnapshot(ctx, snap); err != nil {
			return adminError(err)
		}
	}
	return nil
}

func (r *Repository) persistAuditSnapshot(ctx context.Context, snap pendingAuditSnapshot) error {
	return pgx.BeginTxFunc(ctx, r.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		q := db.New(tx)
		var slot int32
		var err error
		if snap.bucket == nil {
			slot, err = q.NextAuditSnapshotSlot(ctx)
		} else {
			// Allocate after acquiring the bucket lock. Under READ COMMITTED the next
			// statement sees slots committed by the previous holder on any instance.
			if err = q.LockAuditSnapshotBucket(ctx, int32(*snap.bucket)); err != nil {
				return err
			}
			slot, err = q.PickAuditSnapshotSlotInBucket(ctx, int32(*snap.bucket*64))
		}
		if err != nil {
			return err
		}
		return q.UpsertAuditSnapshot(ctx, db.UpsertAuditSnapshotParams{
			Slot:       slot,
			Token:      snap.token,
			Visibility: snap.visibility,
			Epoch:      snap.epoch,
		})
	})
}

func (r *Repository) View(ctx context.Context, fn func(a.Store) error) error {
	return r.adminTransaction(ctx, false, fn)
}

func (r *Repository) Write(ctx context.Context, fn func(a.Store) error) error {
	return r.adminTransaction(ctx, true, fn)
}

func (s *adminStore) Role(ctx context.Context, id string) (out a.Role, err error) {
	row, err := s.q.GetAdminRole(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, a.ErrNotFound
	}
	if err != nil {
		return out, adminError(err)
	}
	if json.Unmarshal(row.Definition, &out) != nil {
		return out, a.ErrUnavailable
	}
	at := row.CreatedAt.Time.UTC()
	out.CreatedAt = &at
	return out, nil
}

func (s *adminStore) ListRoles(ctx context.Context, q a.RoleQuery) ([]a.Role, error) {
	out := []a.Role{}
	params := db.ListAdminRolesParams{
		Keyword:    q.Keyword,
		Capability: q.Capability,
		PageLimit:  int32(q.Limit),
	}
	if q.Before != nil {
		params.BeforeTime = pgTimestamptz(q.Before.CreatedAt)
		params.BeforeID = q.Before.ID
	}
	rows, err := s.q.ListAdminRoles(ctx, params)
	if err != nil {
		return out, adminError(err)
	}
	for _, row := range rows {
		var role a.Role
		if json.Unmarshal(row.Definition, &role) != nil {
			return out, a.ErrUnavailable
		}
		at := row.CreatedAt.Time.UTC()
		role.CreatedAt = &at
		out = append(out, role)
	}
	return out, nil
}

func (s *adminStore) Effective(ctx context.Context, subject string) (a.Effective, error) {
	out := a.Effective{Subject: subject, Revision: "0", Grants: []a.Grant{}, AuthorizationMode: a.ExplicitGrants}
	revision, err := s.q.GetAdminSubjectRevision(ctx, subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, adminError(err)
	}
	out.Revision = strconv.FormatInt(revision, 10)
	rows, err := s.q.ListSubjectAdminGrants(ctx, subject)
	if err != nil {
		return out, adminError(err)
	}
	for _, row := range rows {
		var g a.Grant
		if json.Unmarshal(row.Definition, &g.Role) != nil {
			return out, a.ErrUnavailable
		}
		g.Scope = a.Scope{School: row.School, Group: row.GroupID, Module: row.Module}
		out.Grants = append(out.Grants, g)
	}
	if len(out.Grants) > 1000 {
		return out, a.ErrUnavailable
	}
	return out, nil
}

func (s *adminStore) CreateRole(ctx context.Context, r a.Role) error {
	count, err := s.q.CountAdminRoles(ctx)
	if err != nil {
		return adminError(err)
	}
	if count >= 1000 {
		return a.ErrConflict
	}
	stored := r
	stored.CreatedAt = nil
	b, _ := json.Marshal(stored)
	at := time.Now().UTC()
	if r.CreatedAt != nil {
		at = r.CreatedAt.UTC()
	}
	return adminError(s.q.InsertAdminRole(ctx, db.InsertAdminRoleParams{
		ID:         r.ID,
		Definition: b,
		CreatedAt:  pgTimestamptz(at),
	}))
}

func (s *adminStore) ListAdministrators(ctx context.Context, q a.AdministratorQuery) ([]a.AdministratorSummary, error) {
	out := []a.AdministratorSummary{}
	scopes, _ := json.Marshal(q.Scopes)
	rows, err := s.q.ListAdministrators(ctx, db.ListAdministratorsParams{
		RoleID:       q.RoleID,
		Capability:   q.Capability,
		AfterSubject: q.AfterSubject,
		Scopes:       scopes,
		PageLimit:    int32(q.Limit),
	})
	if err != nil {
		return out, adminError(err)
	}
	subjects := make([]string, 0, len(rows))
	indexBySubject := make(map[string]int, len(rows))
	for _, row := range rows {
		indexBySubject[row.Subject] = len(out)
		subjects = append(subjects, row.Subject)
		out = append(out, a.AdministratorSummary{
			Subject:  row.Subject,
			Revision: strconv.FormatInt(row.Revision, 10),
			Grants:   []a.Grant{},
		})
	}
	if len(subjects) == 0 {
		return out, nil
	}
	grantRows, err := s.q.ListAdministratorsGrants(ctx, db.ListAdministratorsGrantsParams{
		Subjects:   subjects,
		RoleID:     q.RoleID,
		Capability: q.Capability,
		Scopes:     scopes,
	})
	if err != nil {
		return out, adminError(err)
	}
	for _, row := range grantRows {
		var g a.Grant
		if json.Unmarshal(row.Definition, &g.Role) != nil {
			return out, a.ErrUnavailable
		}
		g.Scope = a.Scope{School: row.School, Group: row.GroupID, Module: row.Module}
		idx, ok := indexBySubject[row.Subject]
		if !ok {
			return out, a.ErrUnavailable
		}
		out[idx].Grants = append(out[idx].Grants, g)
	}
	return out, nil
}

func (s *adminStore) ApplyGrantChanges(ctx context.Context, subject, expectedRevision string, add, revoke []a.GrantTarget, actor string, at time.Time) (a.Revision, error) {
	subTx, err := s.tx.Begin(ctx)
	if err != nil {
		return a.Revision{}, adminError(err)
	}
	abort := func(e error) (a.Revision, error) {
		_ = subTx.Rollback(context.Background())
		return a.Revision{}, adminError(e)
	}
	sq := db.New(subTx)
	if err := sq.EnsureAdminSubject(ctx, subject); err != nil {
		return abort(err)
	}
	revision, err := sq.LockAdminSubjectRevision(ctx, subject)
	if err != nil {
		return abort(err)
	}
	if strconv.FormatInt(revision, 10) != expectedRevision {
		return abort(a.ErrConflict)
	}
	for _, t := range revoke {
		n, err := sq.DeleteAdminGrant(ctx, db.DeleteAdminGrantParams{
			Subject: subject,
			RoleID:  t.RoleID,
			School:  t.Scope.School,
			GroupID: t.Scope.Group,
			Module:  t.Scope.Module,
		})
		if err != nil {
			return abort(err)
		}
		if n != 1 {
			return abort(a.ErrConflict)
		}
	}
	if len(add) > 0 {
		count, err := sq.CountSubjectAdminGrants(ctx, subject)
		if err != nil {
			return abort(err)
		}
		if int(count)+len(add) > 1000 {
			return abort(a.ErrConflict)
		}
		for _, t := range add {
			if _, err := sq.InsertAdminGrant(ctx, db.InsertAdminGrantParams{
				Subject: subject,
				RoleID:  t.RoleID,
				School:  t.Scope.School,
				GroupID: t.Scope.Group,
				Module:  t.Scope.Module,
			}); err != nil {
				return abort(err)
			}
		}
	}
	revision, err = sq.BumpAdminSubjectRevision(ctx, subject)
	if err != nil {
		return abort(err)
	}
	revStr := strconv.FormatInt(revision, 10)
	subStore := &adminStore{tx: subTx, q: sq}
	for _, t := range revoke {
		if err := subStore.Record(ctx, a.Record{Source: "platform", Actor: actor, Action: "role.revoke", Target: subject, RoleID: t.RoleID, Revision: revStr, Scope: t.Scope, Result: "success", CreatedAt: at}); err != nil {
			return abort(err)
		}
	}
	for _, t := range add {
		if err := subStore.Record(ctx, a.Record{Source: "platform", Actor: actor, Action: "role.grant", Target: subject, RoleID: t.RoleID, Revision: revStr, Scope: t.Scope, Result: "success", CreatedAt: at}); err != nil {
			return abort(err)
		}
	}
	if err := subTx.Commit(ctx); err != nil {
		return a.Revision{}, adminError(err)
	}
	return a.Revision{Revision: revStr}, nil
}

func (s *adminStore) Change(ctx context.Context, subject string, m a.Mutation, revoke bool) (a.Revision, error) {
	out := a.Revision{}
	if err := s.q.EnsureAdminSubject(ctx, subject); err != nil {
		return out, adminError(err)
	}
	revision, err := s.q.LockAdminSubjectRevision(ctx, subject)
	if err != nil {
		return out, adminError(err)
	}
	if strconv.FormatInt(revision, 10) != m.ExpectedRevision {
		return out, a.ErrConflict
	}
	var affected int64
	if revoke {
		affected, err = s.q.DeleteAdminGrant(ctx, db.DeleteAdminGrantParams{
			Subject: subject,
			RoleID:  m.RoleID,
			School:  m.Scope.School,
			GroupID: m.Scope.Group,
			Module:  m.Scope.Module,
		})
	} else {
		count, countErr := s.q.CountSubjectAdminGrants(ctx, subject)
		if countErr != nil {
			return out, adminError(countErr)
		}
		if count >= 1000 {
			return out, a.ErrConflict
		}
		affected, err = s.q.InsertAdminGrant(ctx, db.InsertAdminGrantParams{
			Subject: subject,
			RoleID:  m.RoleID,
			School:  m.Scope.School,
			GroupID: m.Scope.Group,
			Module:  m.Scope.Module,
		})
	}
	if err != nil {
		return out, adminError(err)
	}
	if affected != 1 {
		return out, a.ErrConflict
	}
	revision, err = s.q.BumpAdminSubjectRevision(ctx, subject)
	if err != nil {
		return out, adminError(err)
	}
	out.Revision = strconv.FormatInt(revision, 10)
	return out, nil
}

func (s *adminStore) Record(ctx context.Context, r a.Record) error {
	raw, _ := json.Marshal(r)
	return adminError(s.q.InsertAdminAudit(ctx, db.InsertAdminAuditParams{
		Actor:     r.Actor,
		Action:    r.Action,
		Target:    r.Target,
		Data:      raw,
		CreatedAt: pgTimestamptz(r.CreatedAt),
		School:    r.Scope.School,
		GroupID:   r.Scope.Group,
		Module:    r.Scope.Module,
		Reason:    r.Reason,
		Result:    r.Result,
	}))
}

func (s *adminStore) Replay(ctx context.Context, actor, key, hash string, now time.Time) ([]byte, error) {
	row, err := s.q.GetAdminReplay(ctx, db.GetAdminReplayParams{Actor: actor, Key: key})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, adminError(err)
	}
	if !now.Before(row.CreatedAt.Time.Add(24 * time.Hour)) {
		return nil, nil
	}
	if row.Digest != hash {
		return nil, a.ErrConflict
	}
	return row.Result, nil
}

func (s *adminStore) SaveReplay(ctx context.Context, actor, key, hash string, b []byte, at time.Time) error {
	if err := s.q.DeleteExpiredAdminReplay(ctx, db.DeleteExpiredAdminReplayParams{
		Actor:     actor,
		Key:       key,
		CreatedAt: pgTimestamptz(at.Add(-24 * time.Hour)),
	}); err != nil {
		return adminError(err)
	}
	return adminError(s.q.InsertAdminReplay(ctx, db.InsertAdminReplayParams{
		Actor:     actor,
		Key:       key,
		Digest:    hash,
		Result:    b,
		CreatedAt: pgTimestamptz(at),
	}))
}
