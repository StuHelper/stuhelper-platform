// Package policy defines typed, centrally managed runtime configuration.
package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
)

var (
	ErrInvalid     = errors.New("invalid_input")
	ErrConflict    = errors.New("conflict")
	ErrNotFound    = errors.New("not_found")
	ErrUnavailable = errors.New("unavailable")
)

const Capability = "platform.policies.manage"

type Scope string

const (
	Global            Scope = "global"
	SchoolOverridable Scope = "school_overridable"
)

type ValueType string

const (
	Int             ValueType = "int"
	DurationSeconds ValueType = "duration_seconds"
	Bytes           ValueType = "bytes"
	Bool            ValueType = "bool"
	String          ValueType = "string"
	Enum            ValueType = "enum"
	IntArray        ValueType = "int_array"
)

type Descriptor struct {
	Key, Module              string
	Scope                    Scope
	ValueType                ValueType
	Unit                     string
	Default                  json.RawMessage
	Min, Max                 *int64
	EnumValues               []string
	TitleKey, DescriptionKey string
}

var (
	keyPattern    = regexp.MustCompile(`^[a-z][a-z0-9-]*(\.[a-z][a-z0-9_-]*)+$`)
	schoolPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
)

func ValidSchool(school string) bool { return schoolPattern.MatchString(school) }

type Registry struct {
	mu          sync.RWMutex
	descriptors map[string]Descriptor
}

func NewRegistry() *Registry { return &Registry{descriptors: make(map[string]Descriptor)} }

func (r *Registry) Register(d Descriptor) error {
	if len(d.Key) > 128 || !keyPattern.MatchString(d.Key) || strings.SplitN(d.Key, ".", 2)[0] != d.Module ||
		(d.Scope != Global && d.Scope != SchoolOverridable) || d.TitleKey == "" || d.DescriptionKey == "" {
		return ErrInvalid
	}
	if err := d.validateBounds(); err != nil {
		return err
	}
	value, err := d.normalize(d.Default)
	if err != nil {
		return err
	}
	d.Default = value
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.descriptors[d.Key]; exists {
		return ErrConflict
	}
	r.descriptors[d.Key] = copyDescriptor(d)
	return nil
}

func (r *Registry) Lookup(key string) (Descriptor, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.descriptors[key]
	return copyDescriptor(d), ok
}

func (r *Registry) Descriptors() []Descriptor {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]Descriptor, 0, len(r.descriptors))
	for _, d := range r.descriptors {
		result = append(result, copyDescriptor(d))
	}
	slices.SortFunc(result, func(a, b Descriptor) int { return strings.Compare(a.Key, b.Key) })
	return result
}

func copyDescriptor(d Descriptor) Descriptor {
	d.Default = bytes.Clone(d.Default)
	d.EnumValues = slices.Clone(d.EnumValues)
	if d.Min != nil {
		minimum := *d.Min
		d.Min = &minimum
	}
	if d.Max != nil {
		maximum := *d.Max
		d.Max = &maximum
	}
	return d
}

func (d Descriptor) validateBounds() error {
	switch d.ValueType {
	case Int, DurationSeconds, Bytes, IntArray:
		if d.Min != nil && d.Max != nil && *d.Min > *d.Max {
			return ErrInvalid
		}
	default:
		if d.Min != nil || d.Max != nil {
			return ErrInvalid
		}
	}
	if d.ValueType != Enum {
		if len(d.EnumValues) != 0 {
			return ErrInvalid
		}
		return nil
	}
	seen := make(map[string]bool, len(d.EnumValues))
	for _, value := range d.EnumValues {
		if value == "" || seen[value] {
			return ErrInvalid
		}
		seen[value] = true
	}
	return nil
}

// normalize validates a wire value and returns its canonical JSON encoding.
func (d Descriptor) normalize(raw json.RawMessage) (json.RawMessage, error) {
	var value any
	switch d.ValueType {
	case Int, DurationSeconds, Bytes:
		value = new(int64)
	case Bool:
		value = new(bool)
	case String, Enum:
		value = new(string)
	case IntArray:
		// Decode individual elements through pointers so null never becomes 0.
		value = new([]*int64)
	default:
		return nil, ErrInvalid
	}
	// Cap raw input generously so PostgreSQL jsonb whitespace expansion never
	// rejects a value whose canonical JSON stays within the 32 KiB limit.
	if len(raw) > 128*1024 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, value) != nil {
		return nil, ErrInvalid
	}
	check := func(n int64) bool {
		return (d.ValueType != DurationSeconds && d.ValueType != Bytes || n >= 0) &&
			(d.Min == nil || n >= *d.Min) && (d.Max == nil || n <= *d.Max)
	}
	switch v := value.(type) {
	case *int64:
		if !check(*v) {
			return nil, ErrInvalid
		}
	case *[]*int64:
		for _, n := range *v {
			if n == nil || !check(*n) {
				return nil, ErrInvalid
			}
		}
	case *string:
		if strings.ContainsRune(*v, 0) || (d.ValueType == Enum && !slices.Contains(d.EnumValues, *v)) {
			return nil, ErrInvalid
		}
	}
	canonical, err := json.Marshal(value)
	if err != nil || len(canonical) > 32*1024 {
		return nil, ErrInvalid
	}
	return canonical, nil
}
