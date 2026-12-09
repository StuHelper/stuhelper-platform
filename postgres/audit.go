package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/fnv"
	"strconv"
	"strings"

	sq "github.com/Masterminds/squirrel"
	a "github.com/StuHelper/stuhelper-platform/admin"
	"github.com/StuHelper/stuhelper-platform/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

var psql = sq.StatementBuilder.PlaceholderFormat(sq.Dollar)

// PostgreSQL visibility pins committed membership, including transactions that
// allocated an ID before the first page but had not yet committed. Retention
// changes invalidate the snapshot instead of silently omitting removed rows.
func (s *adminStore) ReadAudit(ctx context.Context, q a.AuditRequest) (a.AuditBatch, error) {
	out := a.AuditBatch{Records: []a.Record{}}
	epoch, err := s.q.GetAuditRetentionEpoch(ctx)
	if err != nil {
		return out, adminError(err)
	}
	var visibility string
	if q.Snapshot == "" {
		visibility, err = s.q.CurrentSnapshotText(ctx)
		if err != nil {
			return out, adminError(err)
		}
		token := make([]byte, 16)
		if _, err := rand.Read(token); err != nil {
			return out, a.ErrUnavailable
		}
		out.Snapshot = hex.EncodeToString(token)
		var bucket *int
		if q.Principal.Valid() {
			h := fnv.New32a()
			_, _ = h.Write([]byte(q.Principal.Key()))
			b := int(h.Sum32() % 64)
			bucket = &b
		}
		// Queue snapshot persistence until after the read-only transaction commits.
		s.pendingSnapshots = append(s.pendingSnapshots, pendingAuditSnapshot{
			bucket:     bucket,
			token:      out.Snapshot,
			visibility: visibility,
			epoch:      epoch,
		})
	} else {
		if len(q.Snapshot) != 32 {
			return out, a.ErrUnavailable
		}
		if _, err := hex.DecodeString(q.Snapshot); err != nil {
			return out, a.ErrUnavailable
		}
		foundPending := false
		for i := len(s.pendingSnapshots) - 1; i >= 0; i-- {
			if s.pendingSnapshots[i].token == q.Snapshot && s.pendingSnapshots[i].epoch == epoch {
				visibility = s.pendingSnapshots[i].visibility
				foundPending = true
				break
			}
		}
		if !foundPending {
			visibility, err = s.q.LookupAuditSnapshot(ctx, db.LookupAuditSnapshotParams{
				Token: q.Snapshot,
				Epoch: epoch,
			})
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return out, a.ErrSnapshotExpired
				}
				return out, adminError(err)
			}
		}
		out.Snapshot = q.Snapshot
	}

	scopes, _ := json.Marshal(q.Scopes)
	// Build dynamic audit query with Masterminds/squirrel (zero string-concatenated SQL).
	// Keep `?` placeholder in subquery so outer psql (Dollar) numbers all parameters cleanly.
	scopeExists := sq.Select("1").
		From(`jsonb_to_recordset(?::jsonb) AS s(school text,"group" text,module text)`).
		Where(`(s.school = '*' OR a.school = s.school)`).
		Where(`(s."group" = '*' OR a.group_id = s."group")`).
		Where(`(s.module = '*' OR a.module = s.module)`)
	scopeSQL, _, err := scopeExists.ToSql()
	if err != nil {
		return out, adminError(err)
	}

	builder := psql.Select(
		"id",
		"actor",
		"action",
		"target",
		"school",
		"group_id",
		"module",
		"reason",
		"result",
		"created_at",
		"COALESCE(data->>'role_id','')",
		"COALESCE(data->>'revision','')",
	).
		From("platform.audit a").
		Where("pg_visible_in_snapshot(recorded_xid, ?::pg_snapshot)", visibility).
		Where("EXISTS ("+scopeSQL+")", scopes).
		Where(sq.Lt{"created_at": q.Until})

	if q.Target != "" {
		builder = builder.Where(sq.Eq{"target": q.Target})
	}
	if q.Actor != "" {
		builder = builder.Where(sq.Eq{"actor": q.Actor})
	}
	if q.Action != "" {
		builder = builder.Where(sq.Eq{"action": q.Action})
	}
	if !q.From.IsZero() {
		builder = builder.Where(sq.GtOrEq{"created_at": q.From})
	}

	if q.Before != nil {
		switch cmp := strings.Compare("platform", q.Before.Source); {
		case cmp < 0:
			builder = builder.Where(sq.LtOrEq{"created_at": q.Before.Time})
		case cmp > 0:
			builder = builder.Where(sq.Lt{"created_at": q.Before.Time})
		default:
			builder = builder.Where(`(created_at, (id::text) COLLATE "C") < (?, ?::text COLLATE "C")`, q.Before.Time, q.Before.ID)
		}
	}

	queryText, args, err := builder.
		OrderBy(`created_at DESC`, `(id::text) COLLATE "C" DESC`).
		Limit(uint64(q.Limit)).
		ToSql()
	if err != nil {
		return out, adminError(err)
	}

	rows, err := s.tx.Query(ctx, queryText, args...)
	if err != nil {
		return out, adminError(err)
	}
	defer rows.Close()
	for rows.Next() {
		r := a.Record{Source: "platform"}
		var id int64
		if err = rows.Scan(&id, &r.Actor, &r.Action, &r.Target, &r.Scope.School, &r.Scope.Group, &r.Scope.Module, &r.Reason, &r.Result, &r.CreatedAt, &r.RoleID, &r.Revision); err != nil {
			return out, adminError(err)
		}
		r.ID = strconv.FormatInt(id, 10)
		out.Records = append(out.Records, r)
	}
	return out, adminError(rows.Err())
}
