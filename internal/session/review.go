package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
)

// schemaNode is the part of a JSON schema checkReview reads: the subset review.schema.json uses.
type schemaNode struct {
	Type                 any                    `json:"type"`
	Required             []string               `json:"required"`
	AdditionalProperties *bool                  `json:"additionalProperties"`
	Properties           map[string]*schemaNode `json:"properties"`
	Items                *schemaNode            `json:"items"`
	Enum                 []any                  `json:"enum"`
	Pattern              string                 `json:"pattern"`
}

// reviewShape is review.schema.json, parsed.
var reviewShape = sync.OnceValues(func() (*schemaNode, error) {
	var root schemaNode
	err := json.Unmarshal(reviewSchema, &root)
	return &root, err
})

// checkReview says why b is not a review as review.schema.json describes it, or nil.
func checkReview(b []byte) error {
	root, err := reviewShape()
	if err != nil {
		return fmt.Errorf("reading the review schema: %w", err)
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	if why := violation("review", root, v); why != "" {
		return errors.New(firstWords(why))
	}
	return nil
}

// violation checks v against the subset of JSON Schema review.schema.json uses (type, enum, pattern, required,
// additionalProperties false, properties, items) and returns the first violation, or "" when v conforms.
func violation(path string, n *schemaNode, v any) string {
	types, ok := n.Type.([]any)
	if !ok {
		types = []any{n.Type}
	}
	typeOK := false
	for _, typ := range types {
		switch typ {
		case "object":
			_, typeOK = v.(map[string]any)
		case "array":
			_, typeOK = v.([]any)
		case "string":
			_, typeOK = v.(string)
		case "boolean":
			_, typeOK = v.(bool)
		case "integer":
			f, isNum := v.(float64)
			typeOK = isNum && f == float64(int64(f))
		case "null":
			typeOK = v == nil
		}
		if typeOK {
			break
		}
	}
	if !typeOK {
		return fmt.Sprintf("%s: %v is not of type %v", path, v, n.Type)
	}
	if n.Enum != nil && !slices.Contains(n.Enum, v) {
		return fmt.Sprintf("%s: %v is not one of %v", path, v, n.Enum)
	}
	if s, isString := v.(string); isString && n.Pattern != "" && !regexp.MustCompile(n.Pattern).MatchString(s) {
		return fmt.Sprintf("%s: %q does not match %s", path, s, n.Pattern)
	}
	if obj, isObj := v.(map[string]any); isObj {
		for _, name := range n.Required {
			if _, present := obj[name]; !present {
				return fmt.Sprintf("%s: %s is missing", path, name)
			}
		}
		for name, val := range obj {
			p := n.Properties[name]
			if p == nil {
				if n.AdditionalProperties != nil && !*n.AdditionalProperties {
					return fmt.Sprintf("%s: unknown property %s", path, name)
				}
				continue
			}
			if msg := violation(path+"."+name, p, val); msg != "" {
				return msg
			}
		}
	}
	if arr, isArr := v.([]any); isArr && n.Items != nil {
		for i, val := range arr {
			if msg := violation(fmt.Sprintf("%s[%d]", path, i), n.Items, val); msg != "" {
				return msg
			}
		}
	}
	return ""
}
