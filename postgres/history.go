package postgres

import (
	"context"
	"errors"
	"regexp"
	"time"

	h "github.com/StuHelper/stuhelper-platform/modulehistory"
	"github.com/StuHelper/stuhelper-platform/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

var identifier = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

func (r *Repository) State(ctx context.Context, name string) (h.State, error) {
	if !identifier.MatchString(name) || r == nil || r.Pool == nil {
		return h.Unknown, h.ErrUnavailable
	}
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, err := db.New(r.Pool).InstallationState(call, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return h.Unknown, nil
	}
	state := h.State(raw)
	if err != nil || (state != h.Installed && state != h.NeverInstalled) {
		return h.Unknown, h.ErrUnavailable
	}
	return state, nil
}

// Initialize records explicitly verified absence. Existing facts cannot be
// replaced; in particular an installed module can never become never-installed.
func (r *Repository) Initialize(ctx context.Context, names []string) error {
	return r.record(ctx, names, h.NeverInstalled)
}

func (r *Repository) ObserveInstalled(ctx context.Context, names []string) error {
	return r.record(ctx, names, h.Installed)
}

func (r *Repository) record(ctx context.Context, names []string, state h.State) error {
	if len(names) > 200 || r == nil || r.Pool == nil {
		return h.ErrUnavailable
	}
	seen := map[string]bool{}
	for _, name := range names {
		if !identifier.MatchString(name) || seen[name] {
			return h.ErrUnavailable
		}
		seen[name] = true
	}
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, err := r.Pool.Begin(call)
	if err != nil {
		return h.ErrUnavailable
	}
	defer tx.Rollback(context.Background())

	q := db.New(tx)
	// Serializes installation with explicit absence initialization in all processes.
	if err := q.LockInstallations(call); err != nil {
		return h.ErrUnavailable
	}
	for _, name := range names {
		raw, err := q.InstallationState(call, name)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return h.ErrUnavailable
		}
		old := h.State(raw)
		if old != "" && state == h.NeverInstalled {
			return h.ErrUnavailable
		}
		if old == h.Installed {
			continue
		}
		if err := q.UpsertInstallation(call, db.UpsertInstallationParams{
			Module: name,
			State:  string(state),
		}); err != nil {
			return h.ErrUnavailable
		}
		if err := q.InsertInstallationAudit(call, db.InsertInstallationAuditParams{
			Target: name,
			State:  string(state),
		}); err != nil {
			return h.ErrUnavailable
		}
	}
	if tx.Commit(call) != nil {
		return h.ErrUnavailable
	}
	return nil
}
