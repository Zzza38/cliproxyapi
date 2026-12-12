package models

import (
	"slices"
	"strings"
)

// UltrafastTier returns explicit tier metadata from an upstream model entry.
func UltrafastTier(model map[string]any) map[string]any {
	tiers, _ := model["service_tiers"].([]any)
	for _, raw := range tiers {
		tier, _ := raw.(map[string]any)
		if isUltrafast(stringModelValue(tier, "id")) {
			return ultrafastTierMetadata(tier)
		}
	}
	if len(tiers) == 0 {
		legacyTiers, _ := model["additional_speed_tiers"].([]any)
		for _, raw := range legacyTiers {
			if tier, ok := raw.(string); ok && isUltrafast(tier) {
				return ultrafastTierMetadata(nil)
			}
		}
	}
	return nil
}

func ultrafastTierMetadata(source map[string]any) map[string]any {
	name := stringModelValue(source, "name")
	if name == "" {
		name = "Ultrafast"
	}
	return map[string]any{
		"id":          "ultrafast",
		"name":        name,
		"description": stringModelValue(source, "description"),
	}
}

func isUltrafast(id string) bool {
	return strings.EqualFold(strings.TrimSpace(id), "ultrafast")
}

func applyUltrafastTier(entry, model map[string]any) {
	tiers, _ := entry["service_tiers"].([]any)
	tiers = slices.DeleteFunc(tiers, func(raw any) bool {
		tier, _ := raw.(map[string]any)
		return isUltrafast(stringModelValue(tier, "id"))
	})
	speedTiers, _ := entry["additional_speed_tiers"].([]any)
	speedTiers = slices.DeleteFunc(speedTiers, func(raw any) bool {
		tier, _ := raw.(string)
		return isUltrafast(tier)
	})
	if tier := UltrafastTier(model); tier != nil {
		tiers = append(tiers, tier)
		speedTiers = append(speedTiers, "ultrafast")
	} else if isUltrafast(stringModelValue(entry, "default_service_tier")) {
		entry["default_service_tier"] = nil
	}
	if tiers != nil {
		entry["service_tiers"] = tiers
	}
	if speedTiers != nil {
		entry["additional_speed_tiers"] = speedTiers
	}
}
