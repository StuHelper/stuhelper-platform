package policy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Revisions are safe to compare in JSON clients using JavaScript numbers.
const maxRevision int64 = 9007199254740991

type Change struct {
	Target
	Actor, IdempotencyKey, Reason string
	ExpectedRevision              int64
}

func (s *Store) Update(ctx context.Context, change Change, value json.RawMessage) (Current, error) {
	return s.mutate(ctx, change, value, nil)
}

func (s *Store) Rollback(ctx context.Context, change Change, revision int64) (Current, error) {
	if revision < 0 || revision > maxRevision {
		return Current{}, ErrInvalid
	}
	return s.mutate(ctx, change, nil, &revision)
}

func (s *Store) writeDescriptor(target Target) (Descriptor, error) {
	d, err := s.descriptor(target)
	if err == nil && target.SchoolID != "" && d.Scope != SchoolOverridable {
		return Descriptor{}, ErrInvalid
	}
	return d, err
}

func (s *Store) mutate(ctx context.Context, in Change, value json.RawMessage, rollback *int64) (Current, error) {
	d, err := s.writeDescriptor(in.Target)
	if err != nil {
		return Current{}, err
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if !validChange(in) {
		return Current{}, ErrInvalid
	}
	action := "policy.update"
	if rollback != nil {
		action = "policy.rollback"
	} else if value, err = d.normalize(value); err != nil {
		return Current{}, err
	}
	request, err := json.Marshal(struct {
		Change
		Value    json.RawMessage
		Rollback *int64
	}{in, value, rollback})
	if err != nil {
		return Current{}, ErrInvalid
	}
	digest := sha256.Sum256(request)
	record := MutationRecord{Actor: in.Actor, IdempotencyKey: in.IdempotencyKey, Digest: hex.EncodeToString(digest[:]), Action: action, Module: d.Module}
	if s.repo == nil {
		return Current{}, ErrUnavailable
	}
	defer s.Invalidate(in.Key) // Also discard entries after an ambiguous commit.
	err = s.repo.Transact(ctx, func(tx Transaction) error {
		if err := tx.Lock(ctx, in.Actor, in.IdempotencyKey, in.Key); err != nil {
			return err
		}
		prior, saved, err := tx.Request(ctx, in.Actor, in.IdempotencyKey)
		if err == nil {
			if prior != record.Digest {
				return ErrConflict
			}
			record.Result = saved
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		current, err := effective(ctx, tx, in.Target, d)
		if err != nil {
			return err
		}
		if current.Revision != in.ExpectedRevision || current.Revision == maxRevision {
			return ErrConflict
		}
		if rollback != nil {
			value, err = rollbackValue(ctx, tx, in.Target, d, *rollback)
			if err != nil {
				return err
			}
		}
		next := Revision{Revision: current.Revision + 1, Value: value, PreviousValue: current.Value, UpdatedBy: in.Actor,
			Reason: in.Reason, UpdatedAt: time.Now().UTC()}
		record.Result = Current{Key: in.Key, SchoolID: in.SchoolID, Value: value, Revision: next.Revision, Source: "global"}
		if in.SchoolID != "" {
			record.Result.Source = "school"
		}
		return tx.Save(ctx, in.Target, next, record)
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalid) {
			return Current{}, err
		}
		return Current{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return record.Result, nil
}

func rollbackValue(ctx context.Context, tx Transaction, target Target, d Descriptor, revision int64) (json.RawMessage, error) {
	if revision == 0 {
		first, err := tx.Revision(ctx, target, 1)
		if err != nil {
			return nil, err
		}
		return d.normalize(first.PreviousValue)
	}
	historical, err := tx.Revision(ctx, target, revision)
	if err != nil {
		return nil, err
	}
	return d.normalize(historical.Value)
}

func validChange(in Change) bool {
	if in.Actor == "" || len(in.Actor) > 1024 || !utf8.ValidString(in.Actor) || strings.ContainsFunc(in.Actor, unicode.IsControl) ||
		in.ExpectedRevision < 0 || in.ExpectedRevision > maxRevision ||
		len(in.IdempotencyKey) < 1 || len(in.IdempotencyKey) > 128 ||
		len(in.Reason) > 512 || !utf8.ValidString(in.Reason) || strings.ContainsFunc(in.Reason, unicode.IsControl) {
		return false
	}
	for _, r := range in.IdempotencyKey {
		if r < '!' || r > '~' {
			return false
		}
	}
	nonSpace := 0
	for _, r := range in.Reason {
		if !unicode.IsSpace(r) {
			nonSpace++
		}
	}
	return nonSpace >= 4
}
