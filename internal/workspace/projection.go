package workspace

import (
	"bytes"
	"encoding/json"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// wireProjection keeps observation clocks out of semantic diffs without
// modifying domain records, their CAS revisions, or REST representations.
func wireProjection(value any) any {
	switch item := value.(type) {
	case Terminal:
		item.ObservationManaged = true
		if item.Agent != nil {
			agent := *item.Agent
			agent.ObservedAt = nil
			item.Agent = &agent
		}
		return item
	case environment.Profile:
		return profileProjection(item)
	case observability.PIDSample:
		return item
	case *tools.PreparationStatus, tools.PreparationStatus:
		return withoutObservation(value)
	default:
		return value
	}
}

func withoutObservation(value any) map[string]any {
	payload, _ := json.Marshal(value)
	var result map[string]any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	_ = decoder.Decode(&result)
	delete(result, "observed_at")
	return result
}

func profileProjection(profile environment.Profile) map[string]any {
	payload, _ := json.Marshal(profile)
	var result map[string]any
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	_ = decoder.Decode(&result)
	if preparation, ok := result["preparation"].(map[string]any); ok {
		delete(preparation, "observed_at")
	}
	result["compact"] = true
	for _, key := range []string{"desired", "ready"} {
		if resolution, ok := result[key].(map[string]any); ok {
			result[key] = resolutionSummary(resolution)
		}
	}
	return result
}

func resolutionSummary(resolution map[string]any) map[string]any {
	result := map[string]any{}
	for _, key := range []string{"environment_fingerprint", "workspace_build_key", "workspace_image", "valid_until", "tools", "services", "browser"} {
		if value, ok := resolution[key]; ok {
			result[key] = value
		}
	}
	for _, kind := range []string{"tools", "services"} {
		if items, ok := result[kind].([]any); ok {
			for index, item := range items {
				if value, ok := item.(map[string]any); ok {
					summary := map[string]any{}
					for _, key := range []string{"id", "version", "mongo_mode"} {
						if field, ok := value[key]; ok {
							summary[key] = field
						}
					}
					items[index] = summary
				}
			}
		}
	}
	return result
}
