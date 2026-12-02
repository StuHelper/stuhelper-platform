package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
)

type Service struct {
	// AuditProviders is an immutable host registry; a nil provider is configured but unavailable.
	AuditProviders map[string]AuditProvider
	Repo           Repository
	Identity       Identity
	Now            func() time.Time
	Logger         *slog.Logger
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}
func (s Service) identity(ctx context.Context, p account.Principal) (bool, error) {
	if !p.Valid() {
		return false, ErrUnauthenticated
	}
	if s.Identity == nil || s.Repo == nil {
		return false, ErrUnavailable
	}
	b, e := s.Identity.PlatformAdmin(ctx, p)
	if e != nil {
		if errors.Is(e, ErrForbidden) || errors.Is(e, ErrUnauthenticated) {
			return false, e
		}
		return false, ErrUnavailable
	}
	return b, nil
}
func grantsAllow(grants []Grant, cap string, scope Scope) bool {
	for _, g := range grants {
		if slices.Contains(g.Role.Capabilities, cap) && g.Scope.Contains(scope) {
			return true
		}
	}
	return false
}
func allowed(ctx context.Context, st Store, p account.Principal, platform bool, cap string, scope Scope) error {
	// Trusted platform identity grants all capabilities and object scopes.
	if platform {
		return nil
	}
	effective, e := st.Effective(ctx, p.Key())
	if e != nil {
		return e
	}
	if grantsAllow(effective.Grants, cap, scope) {
		return nil
	}
	return ErrForbidden
}

func requireRoleRead(ctx context.Context, st Store, p account.Principal, platform bool) error {
	if platform {
		return nil
	}
	effective, err := st.Effective(ctx, p.Key())
	if err != nil {
		return err
	}
	if hasCapabilityAnyScope(effective.Grants, false, "platform.authorization.read") {
		return nil
	}
	return ErrForbidden
}

// Templates returns non-sensitive role suggestions after verifying the caller's live identity.
func (s Service) Templates(ctx context.Context, p account.Principal) ([]Role, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := s.identity(ctx, p); err != nil {
		return nil, err
	}
	return Templates(), nil
}

// Evaluate accepts an authenticated, trusted principal and the object's actual
// scope supplied by the owning service. No identity or scope comes from a client flag.
// Every call checks current identity. Non-platform administrators also read current
// grants; trusted platform administrators need no explicit grant for any capability.
func (s Service) Evaluate(ctx context.Context, p account.Principal, cap string, scope Scope) error {
	if !validCapability(cap) || !scope.Valid() {
		return ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	platform, e := s.identity(ctx, p)
	if e != nil {
		return e
	}
	if platform {
		return nil
	}
	return s.Repo.View(ctx, func(st Store) error { return allowed(ctx, st, p, false, cap, scope) })
}
func (s Service) Role(ctx context.Context, p account.Principal, id string) (out Role, err error) {
	if !identifier.MatchString(id) {
		return out, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	platform, err := s.identity(ctx, p)
	if err != nil {
		return out, err
	}
	err = s.Repo.View(ctx, func(st Store) error {
		if e := requireRoleRead(ctx, st, p, platform); e != nil {
			return e
		}
		var e error
		out, e = st.Role(ctx, id)
		return e
	})
	return
}
func (s Service) Effective(ctx context.Context, p account.Principal, subject string, scope Scope) (out EffectiveAuthorization, err error) {
	target, parseErr := account.Parse(subject)
	if parseErr != nil || !scope.Valid() {
		return out, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	platform, err := s.identity(ctx, p)
	if err != nil {
		return out, err
	}
	self := p.Key() == subject
	var callerGrants []Grant
	var all Effective
	err = s.Repo.View(ctx, func(st Store) error {
		if !self && !platform {
			caller, e := st.Effective(ctx, p.Key())
			if e != nil {
				return e
			}
			if !grantsAllow(caller.Grants, "platform.authorization.read", scope) {
				return ErrForbidden
			}
			callerGrants = caller.Grants
		}
		var e error
		all, e = st.Effective(ctx, subject)
		return e
	})
	if err != nil {
		return out, err
	}
	if self {
		callerGrants = all.Grants
	}
	// Query target identity only after the caller's read authorization passed and the
	// database view transaction released its connection. A revoked or inactive target
	// is not an active platform administrator, never a 401/403 against the caller.
	targetPlatform := platform
	if !self {
		targetPlatform, err = s.identity(ctx, target)
		if errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnauthenticated) {
			targetPlatform = false
			err = nil
		}
		if err != nil {
			return out, err
		}
	}
	out = EffectiveAuthorization{
		Subject: subject, Revision: all.Revision, Grants: []EffectiveGrant{}, AuthorizationMode: ExplicitGrants,
		CanGrant: !self && grantAllowed(callerGrants, platform, "platform.authorization.manage", scope),
	}
	if targetPlatform {
		out.AuthorizationMode = PlatformAdminAll
	}
	out.Grants = visibleGrants(all.Grants, callerGrants, platform, scope)
	return out, nil
}

func visibleGrants(grants, callerGrants []Grant, platform bool, scope Scope) []EffectiveGrant {
	rows := []EffectiveGrant{}
	positions := map[GrantTarget]int{}
	for _, grant := range grants {
		intersection, ok := grant.Scope.Intersection(scope)
		if !ok {
			continue
		}
		canRevoke := intersection == grant.Scope &&
			grantAllowed(callerGrants, platform, "platform.authorization.manage", grant.Scope) &&
			coversRoleCapabilities(callerGrants, platform, grant.Role, grant.Scope)
		target := GrantTarget{RoleID: grant.Role.ID, Scope: intersection}
		if position, exists := positions[target]; exists {
			rows[position].CanRevoke = rows[position].CanRevoke || canRevoke
			continue
		}
		positions[target] = len(rows)
		grant.Scope = intersection
		rows = append(rows, EffectiveGrant{Grant: grant, CanRevoke: canRevoke})
	}
	return rows
}

func digest(v any) string {
	b, _ := json.Marshal(v)
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}
func (s Service) CreateRole(ctx context.Context, p account.Principal, key string, in RoleInput) (out Role, err error) {
	in.Role.CreatedAt = nil
	if !validRole(in.Role) || !nonBlank(in.Reason, 512) || !validKey(key) {
		return out, ErrInvalid
	}
	in.Role.LabelKey = ""
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	platform, err := s.identity(ctx, p)
	if err != nil {
		return out, err
	}
	if !platform {
		return out, ErrForbidden
	}
	err = s.Repo.Write(ctx, func(st Store) error {
		at := s.now()
		hash := digest([]any{"role.create", in})
		b, e := st.Replay(ctx, p.Key(), key, hash, at)
		if e != nil {
			return e
		}
		if b != nil {
			return json.Unmarshal(b, &out)
		}
		created := in.Role
		created.CreatedAt = &at
		if e = st.CreateRole(ctx, created); e != nil {
			return e
		}
		out = created
		if e = st.Record(ctx, Record{Source: "platform", Actor: p.Key(), Action: "role.create", Target: out.ID, Scope: Global, Reason: in.Reason, Result: "success", CreatedAt: at}); e != nil {
			return e
		}
		b, _ = json.Marshal(out)
		return st.SaveReplay(ctx, p.Key(), key, hash, b, at)
	})
	return
}
func (s Service) Change(ctx context.Context, p account.Principal, subject, key string, in Mutation, revoke bool) (out Revision, err error) {
	if _, e := account.Parse(subject); e != nil || !identifier.MatchString(in.RoleID) || !in.Scope.Valid() || !nonBlank(in.Reason, 512) || !validKey(key) {
		return out, ErrInvalid
	}
	n, e := strconv.ParseInt(in.ExpectedRevision, 10, 64)
	if e != nil || n < 0 || strconv.FormatInt(n, 10) != in.ExpectedRevision {
		return out, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	platform, err := s.identity(ctx, p)
	if err != nil {
		return out, err
	}
	if !revoke && p.Key() == subject {
		return out, ErrForbidden
	}
	err = s.Repo.Write(ctx, func(st Store) error {
		var caller Effective
		if !platform {
			var e error
			caller, e = st.Effective(ctx, p.Key())
			if e != nil {
				return e
			}
			if !grantsAllow(caller.Grants, "platform.authorization.manage", in.Scope) {
				return ErrForbidden
			}
		}
		role, e := st.Role(ctx, in.RoleID)
		if e != nil {
			return e
		}
		if !coversRoleCapabilities(caller.Grants, platform, role, in.Scope) {
			return ErrForbidden
		}
		at := s.now()
		hash := digest([]any{subject, in, revoke})
		b, e := st.Replay(ctx, p.Key(), key, hash, at)
		if e != nil {
			return e
		}
		if b != nil {
			return json.Unmarshal(b, &out)
		}
		out, e = st.Change(ctx, subject, in, revoke)
		if e != nil {
			return e
		}
		action := "role.grant"
		if revoke {
			action = "role.revoke"
		}
		if e = st.Record(ctx, Record{Source: "platform", Actor: p.Key(), Action: action, Target: subject, RoleID: in.RoleID, Revision: out.Revision, Scope: in.Scope, Reason: in.Reason, Result: "success", CreatedAt: at}); e != nil {
			return e
		}
		b, _ = json.Marshal(out)
		return st.SaveReplay(ctx, p.Key(), key, hash, b, at)
	})
	return
}
