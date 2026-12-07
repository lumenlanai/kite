package workflowplan

import (
	"encoding/json"
	"sort"
	"testing"
)

// codex 的严格模式会逐键检查：任何一层对象的 required 少列一个键，调用当场 400。
// 这条门递归到每一层，退回任何一处（删一个 required、去掉 additionalProperties）都会变红。
func TestSchemasAreStrictAllTheWayDown(t *testing.T) {
	for name, raw := range map[string]string{
		"plan": PlanSchema, "executor": ExecutorSchema, "checkpoint": CheckpointSchema, "qa": QASchema,
	} {
		t.Run(name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal([]byte(raw), &doc); err != nil {
				t.Fatalf("not JSON: %v", err)
			}
			checkStrict(t, name, doc)
		})
	}
}

func checkStrict(t *testing.T, path string, node map[string]any) {
	t.Helper()
	if node["type"] == "object" {
		if node["additionalProperties"] != false {
			t.Errorf("%s: additionalProperties must be false", path)
		}
		props, _ := node["properties"].(map[string]any)
		required := map[string]bool{}
		if list, ok := node["required"].([]any); ok {
			for _, key := range list {
				required[key.(string)] = true
			}
		}
		keys := make([]string, 0, len(props))
		for key := range props {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if !required[key] {
				t.Errorf("%s: property %q is not required (codex strict mode rejects this)", path, key)
			}
			if child, ok := props[key].(map[string]any); ok {
				checkStrict(t, path+"."+key, child)
			}
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		checkStrict(t, path+"[]", items)
	}
}
