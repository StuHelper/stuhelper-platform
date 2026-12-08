package policy

import (
	"encoding/json"
	"strconv"
)

const (
	EligibilityCacheTTLKey            = "platform.eligibility_cache_ttl_seconds"
	EligibilityCacheMaxEntriesKey     = "platform.eligibility_cache_max_entries"
	EligibilityCacheTTLSecondsDefault = 5
	EligibilityCacheMaxEntriesDefault = 4096
)

// EligibilityDescriptors supplies the platform's first registered policies.
func EligibilityDescriptors() []Descriptor {
	ttlMin, ttlMax := int64(1), int64(60)
	entriesMin, entriesMax := int64(256), int64(65536)
	return []Descriptor{
		{Key: EligibilityCacheTTLKey, Module: "platform", Scope: Global, ValueType: DurationSeconds, Unit: "seconds",
			Default: json.RawMessage(strconv.Itoa(EligibilityCacheTTLSecondsDefault)), Min: &ttlMin, Max: &ttlMax,
			TitleKey: "policy.eligibility_cache_ttl.title", DescriptionKey: "policy.eligibility_cache_ttl.description"},
		{Key: EligibilityCacheMaxEntriesKey, Module: "platform", Scope: Global, ValueType: Int, Unit: "entries",
			Default: json.RawMessage(strconv.Itoa(EligibilityCacheMaxEntriesDefault)), Min: &entriesMin, Max: &entriesMax,
			TitleKey: "policy.eligibility_cache_max_entries.title", DescriptionKey: "policy.eligibility_cache_max_entries.description"},
	}
}

// NewPlatformRegistry registers the platform policies and accepts further module descriptors.
func NewPlatformRegistry() *Registry {
	registry := NewRegistry()
	for _, d := range EligibilityDescriptors() {
		if err := registry.Register(d); err != nil {
			panic(err)
		}
	}
	return registry
}
