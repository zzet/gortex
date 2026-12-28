package mcp

import (
	"encoding/json"
	"fmt"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

func facadeSchemaMapForTest(t *testing.T, raw any) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(raw)
	require.NoError(t, err)
	var schema map[string]any
	require.NoError(t, json.Unmarshal(encoded, &schema))
	return schema
}

func validateFacadeSchema(schema map[string]any, value any, path string) error {
	if constant, ok := schema["const"]; ok && !facadeJSONValuesEqual(constant, value) {
		return fmt.Errorf("%s: value %v does not match const %v", path, value, constant)
	}
	if choices, ok := schema["enum"].([]any); ok {
		matched := false
		for _, choice := range choices {
			if facadeJSONValuesEqual(choice, value) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: value %v is not in enum", path, value)
		}
	}
	if choices, ok := schema["enum"].([]string); ok {
		matched := false
		for _, choice := range choices {
			if facadeJSONValuesEqual(choice, value) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: value %v is not in enum", path, value)
		}
	}
	if alternatives, ok := schema["anyOf"].([]any); ok {
		matched := false
		for _, raw := range alternatives {
			if candidate, ok := raw.(map[string]any); ok && validateFacadeSchema(candidate, value, path) == nil {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: no anyOf branch accepts value", path)
		}
	}
	if alternatives, ok := schema["oneOf"].([]any); ok {
		matches := 0
		for _, raw := range alternatives {
			if candidate, ok := raw.(map[string]any); ok && validateFacadeSchema(candidate, value, path) == nil {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s: expected one matching oneOf branch, got %d", path, matches)
		}
		return nil
	}

	typeName, _ := schema["type"].(string)
	switch typeName {
	case "object":
		object, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected object, got %T", path, value)
		}
		properties, _ := schema["properties"].(map[string]any)
		for _, field := range facadeSchemaRequiredNames(schema) {
			if _, exists := object[field]; !exists {
				return fmt.Errorf("%s: missing required property %q", path, field)
			}
		}
		if minimum, ok := schema["minProperties"].(float64); ok && float64(len(object)) < minimum {
			return fmt.Errorf("%s: has %d properties, minimum is %.0f", path, len(object), minimum)
		}
		if maximum, ok := schema["maxProperties"].(float64); ok && float64(len(object)) > maximum {
			return fmt.Errorf("%s: has %d properties, maximum is %.0f", path, len(object), maximum)
		}
		additional, constrained := schema["additionalProperties"].(bool)
		for field, child := range object {
			raw, declared := properties[field]
			if !declared {
				if constrained && !additional {
					return fmt.Errorf("%s: undeclared property %q", path, field)
				}
				continue
			}
			childSchema, ok := raw.(map[string]any)
			if ok {
				if err := validateFacadeSchema(childSchema, child, path+"."+field); err != nil {
					return err
				}
			}
		}
	case "array":
		array, ok := value.([]any)
		if !ok {
			encoded, _ := json.Marshal(value)
			if err := json.Unmarshal(encoded, &array); err != nil {
				return fmt.Errorf("%s: expected array, got %T", path, value)
			}
		}
		if raw, ok := schema["items"].(map[string]any); ok {
			for i, child := range array {
				if err := validateFacadeSchema(raw, child, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	case "string":
		text, ok := value.(string)
		if !ok {
			return fmt.Errorf("%s: expected string, got %T", path, value)
		}
		if pattern, ok := schema["pattern"].(string); ok {
			matched, err := regexp.MatchString(pattern, text)
			if err != nil {
				return fmt.Errorf("%s: invalid pattern: %w", path, err)
			}
			if !matched {
				return fmt.Errorf("%s: value %q does not match pattern %q", path, text, pattern)
			}
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("%s: expected boolean, got %T", path, value)
		}
	case "integer", "number":
		switch value.(type) {
		case int, int32, int64, float32, float64:
		default:
			return fmt.Errorf("%s: expected number, got %T", path, value)
		}
	}
	return nil
}

func facadeJSONValuesEqual(left, right any) bool {
	leftJSON, _ := json.Marshal(left)
	rightJSON, _ := json.Marshal(right)
	return string(leftJSON) == string(rightJSON)
}

func facadeSchemaRequiredNames(schema map[string]any) []string {
	var required []string
	switch fields := schema["required"].(type) {
	case []string:
		return fields
	case []any:
		for _, field := range fields {
			if name, ok := field.(string); ok {
				required = append(required, name)
			}
		}
	}
	return required
}
