package models

import (
	"reflect"
	"testing"
)

func TestApplyUltrafastTierRequiresUpstreamEvidence(t *testing.T) {
	priority := map[string]any{"id": "priority", "name": "Fast"}
	template := map[string]any{
		"service_tiers":          []any{priority, map[string]any{"id": "ultrafast"}},
		"additional_speed_tiers": []any{"fast", "ultrafast"},
		"default_service_tier":   "ultrafast",
	}
	entry := cloneCodexClientModelMap(template)
	applyUltrafastTier(entry, nil)
	if got := entry["service_tiers"]; !reflect.DeepEqual(got, []any{priority}) {
		t.Fatalf("service_tiers = %v, want Fast only", got)
	}
	if got := entry["additional_speed_tiers"]; !reflect.DeepEqual(got, []any{"fast"}) {
		t.Fatalf("additional_speed_tiers = %v, want Fast only", got)
	}
	if got := entry["default_service_tier"]; got != nil {
		t.Fatalf("default_service_tier = %v, want nil", got)
	}

	applyUltrafastTier(entry, map[string]any{"additional_speed_tiers": []any{"ultrafast"}})
	if got := UltrafastTier(entry); got["name"] != "Ultrafast" {
		t.Fatalf("Ultrafast tier = %v, want a usable entry", got)
	}
	if got := entry["additional_speed_tiers"]; !reflect.DeepEqual(got, []any{"fast", "ultrafast"}) {
		t.Fatalf("additional_speed_tiers = %v, want Fast and Ultrafast", got)
	}
}
