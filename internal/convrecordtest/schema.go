// Package convrecordtest checks the schema vocabulary of serialized record fixtures.
// It is imported only by tests; it does not participate in production parsing.
package convrecordtest

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

func Validate(schemaJSON []byte, value any) error {
	var schema map[string]any
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var decoded any
	if err = json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	return ValidateObject(schema, schema, decoded)
}
func ValidateObject(root, schema map[string]any, value any) error {
	if ref, ok := schema["$ref"].(string); ok {
		var node any = root
		for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			node = node.(map[string]any)[part]
		}
		return ValidateObject(root, node.(map[string]any), value)
	}
	if expected, ok := schema["const"]; ok && !reflect.DeepEqual(expected, value) {
		return fmt.Errorf("const: %v != %v", value, expected)
	}
	if choices, ok := schema["enum"].([]any); ok {
		found := false
		for _, choice := range choices {
			found = found || reflect.DeepEqual(choice, value)
		}
		if !found {
			return fmt.Errorf("enum: %v", value)
		}
	}
	switch schema["type"] {
	case "object":
		object, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("expected object: %T", value)
		}
		if required, ok := schema["required"].([]any); ok {
			for _, key := range required {
				if _, present := object[key.(string)]; !present {
					return fmt.Errorf("missing %s", key)
				}
			}
		}
		if props, ok := schema["properties"].(map[string]any); ok {
			for key, child := range props {
				if v, present := object[key]; present {
					if err := ValidateObject(root, child.(map[string]any), v); err != nil {
						return fmt.Errorf("%s: %w", key, err)
					}
				}
			}
		}
	case "array":
		list, ok := value.([]any)
		if !ok {
			return fmt.Errorf("expected array: %T", value)
		}
		if n, ok := schema["maxItems"].(float64); ok && len(list) > int(n) {
			return fmt.Errorf("maxItems")
		}
		for _, v := range list {
			if err := ValidateObject(root, schema["items"].(map[string]any), v); err != nil {
				return err
			}
		}
	case "string":
		if _, ok := value.(string); !ok {
			return fmt.Errorf("expected string")
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("expected boolean")
		}
	case "integer":
		n, ok := value.(float64)
		if !ok || n != float64(int64(n)) {
			return fmt.Errorf("expected integer")
		}
		if min, ok := schema["minimum"].(float64); ok && n < min {
			return fmt.Errorf("minimum")
		}
	}
	return nil
}
