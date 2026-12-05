package admin

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
)

const OpsAlertPolicyCapability = "platform.ops-alert-policy.manage"

var opsAlertScope = Scope{School: "*", Group: "*", Module: "platform"}

type OpsAlertPolicy struct {
	Revision        int64 `json:"revision"`
	CooldownSeconds *int  `json:"cooldown_seconds,omitempty"`
}

type OpsAlertPolicyWrite struct {
	Revision        int64 `json:"revision"`
	CooldownSeconds int   `json:"cooldown_seconds"`
}

type OpsAlertPolicyReceipt struct {
	Executor        string     `json:"executor"`
	AppliedRevision int64      `json:"applied_revision"`
	ReportedAt      *time.Time `json:"reported_at,omitempty"`
}

type OpsAlertPolicyStatus struct {
	Policy    OpsAlertPolicy          `json:"policy"`
	Executors []OpsAlertPolicyReceipt `json:"executors"`
}

type opsAlertStore interface {
	Store
	OpsAlertPolicy(context.Context) (OpsAlertPolicy, error)
	SaveOpsAlertPolicy(context.Context, OpsAlertPolicy, time.Time) error
	OpsAlertReceipt(context.Context, string) (OpsAlertPolicyReceipt, error)
	SaveOpsAlertReceipt(context.Context, string, int64, time.Time) (OpsAlertPolicyReceipt, error)
}

func (s Service) OpsAlertPolicy(ctx context.Context, p account.Principal) (out OpsAlertPolicyStatus, err error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	platform, err := s.identity(ctx, p)
	if err != nil {
		return out, err
	}
	err = s.Repo.View(ctx, func(st Store) error {
		if err := allowed(ctx, st, p, platform, OpsAlertPolicyCapability, opsAlertScope); err != nil {
			return err
		}
		repo, ok := st.(opsAlertStore)
		if !ok {
			return ErrUnavailable
		}
		out.Policy, err = repo.OpsAlertPolicy(ctx)
		if err != nil {
			return err
		}
		out.Executors = make([]OpsAlertPolicyReceipt, 0, len(s.OpsAlertExecutors))
		for _, executor := range s.OpsAlertExecutors {
			receipt, err := repo.OpsAlertReceipt(ctx, executor)
			if err != nil {
				return err
			}
			out.Executors = append(out.Executors, receipt)
		}
		return nil
	})
	return
}

func (s Service) ReplaceOpsAlertPolicy(ctx context.Context, p account.Principal, key string, in OpsAlertPolicyWrite) (out OpsAlertPolicy, err error) {
	if !validKey(key) || in.Revision < 0 || in.Revision >= (1<<53)-1 || in.CooldownSeconds < 60 || in.CooldownSeconds > 86400 {
		return out, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	platform, err := s.identity(ctx, p)
	if err != nil {
		return out, err
	}
	err = s.Repo.Write(ctx, func(st Store) error {
		if err := allowed(ctx, st, p, platform, OpsAlertPolicyCapability, opsAlertScope); err != nil {
			return err
		}
		repo, ok := st.(opsAlertStore)
		if !ok {
			return ErrUnavailable
		}
		at := s.now()
		hash := digest([]any{OpsAlertPolicyCapability, in})
		b, err := st.Replay(ctx, p.Key(), key, hash, at)
		if err != nil {
			return err
		}
		if b != nil {
			return json.Unmarshal(b, &out)
		}
		current, err := repo.OpsAlertPolicy(ctx)
		if err != nil {
			return err
		}
		if current.Revision != in.Revision {
			return ErrConflict
		}
		out = OpsAlertPolicy{Revision: in.Revision + 1, CooldownSeconds: &in.CooldownSeconds}
		if err := repo.SaveOpsAlertPolicy(ctx, out, at); err != nil {
			return err
		}
		if err := st.Record(ctx, Record{Source: "platform", Actor: p.Key(), Action: OpsAlertPolicyCapability,
			Target: "ops-alert-policy", Scope: opsAlertScope, Revision: strconv.FormatInt(out.Revision, 10), Result: "success", CreatedAt: at}); err != nil {
			return err
		}
		b, _ = json.Marshal(out)
		return st.SaveReplay(ctx, p.Key(), key, hash, b, at)
	})
	return
}

// WorkerOpsAlertPolicy reads the published policy for an authenticated executor.
// The executor identifier must come from the host credential verifier.
func (s Service) WorkerOpsAlertPolicy(ctx context.Context, executor string) (out OpsAlertPolicy, err error) {
	if !slices.Contains(s.OpsAlertExecutors, executor) {
		return out, ErrForbidden
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err = s.Repo.View(ctx, func(st Store) error {
		repo, ok := st.(opsAlertStore)
		if !ok {
			return ErrUnavailable
		}
		out, err = repo.OpsAlertPolicy(ctx)
		return err
	})
	return
}

func (s Service) AcknowledgeOpsAlertPolicy(ctx context.Context, executor string, revision int64) (out OpsAlertPolicyReceipt, err error) {
	if !slices.Contains(s.OpsAlertExecutors, executor) {
		return out, ErrForbidden
	}
	if revision < 0 || revision > (1<<53)-1 {
		return out, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err = s.Repo.Write(ctx, func(st Store) error {
		repo, ok := st.(opsAlertStore)
		if !ok {
			return ErrUnavailable
		}
		policy, err := repo.OpsAlertPolicy(ctx)
		if err != nil {
			return err
		}
		if revision > policy.Revision {
			return ErrConflict
		}
		out, err = repo.SaveOpsAlertReceipt(ctx, executor, revision, s.now())
		return err
	})
	return
}
