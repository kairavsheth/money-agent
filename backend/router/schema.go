package router

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// The router validates outputs against a subset of JSON Schema that covers what structured-output
// APIs accept: type (one or a list, including "null"), properties, required, additionalProperties
// (false or a schema), items, enum, const, minimum, maximum, minLength, maxLength, pattern,
// minItems, maxItems, anyOf. Any other keyword is rejected when the schema is compiled, so a schema
// can never silently validate less than it says.
//
// One extension: "x-literal" marks a string or number field whose value the model extracted from
// the input. Its value is "amount", "date" or "text", and the value must appear in the input (see
// literal.go). The extension is stripped before the schema is sent to a provider.

const literalKey = "x-literal"

type schema struct {
	types    []string
	props    map[string]*schema
	required []string
	addl     *schema // nil: allowed; noAddl: forbidden
	noAddl   bool
	items    *schema
	enum     []any
	constVal any
	hasConst bool
	min, max *float64
	exMin    *float64 // exclusiveMinimum
	exMax    *float64 // exclusiveMaximum
	minLen   *int
	maxLen   *int
	pattern  *regexp.Regexp
	minItems *int
	maxItems *int
	anyOf    []*schema
	literal  string
}

var schemaKeys = []string{"type", "properties", "required", "additionalProperties", "items", "enum", "const",
	"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "minLength", "maxLength", "pattern", "minItems", "maxItems", "anyOf", literalKey,
	"description", "title", "examples", "$schema", "default"}

// CheckSchema reports whether the router can use a schema (as an output or a tool input schema).
func CheckSchema(raw json.RawMessage) error {
	_, err := compileSchema(raw)
	return err
}

// compileSchema parses a schema document.
func compileSchema(raw json.RawMessage) (*schema, error) {
	var v any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	return compileNode(v, "$")
}

func compileNode(v any, path string) (*schema, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("schema %s: want an object", path)
	}
	s := &schema{}
	for k := range m {
		if !slices.Contains(schemaKeys, k) {
			return nil, fmt.Errorf("schema %s: keyword %q is not supported", path, k)
		}
	}
	switch t := m["type"].(type) {
	case nil:
	case string:
		s.types = []string{t}
	case []any:
		for _, x := range t {
			str, ok := x.(string)
			if !ok {
				return nil, fmt.Errorf("schema %s: type list must hold strings", path)
			}
			s.types = append(s.types, str)
		}
	default:
		return nil, fmt.Errorf("schema %s: bad type", path)
	}
	for _, t := range s.types {
		if !slices.Contains([]string{"object", "array", "string", "number", "integer", "boolean", "null"}, t) {
			return nil, fmt.Errorf("schema %s: unknown type %q", path, t)
		}
	}
	if p, ok := m["properties"]; ok {
		pm, ok := p.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("schema %s: properties must be an object", path)
		}
		s.props = map[string]*schema{}
		for k, sub := range pm {
			c, err := compileNode(sub, path+"."+k)
			if err != nil {
				return nil, err
			}
			s.props[k] = c
		}
	}
	if r, ok := m["required"]; ok {
		rl, ok := r.([]any)
		if !ok {
			return nil, fmt.Errorf("schema %s: required must be a list", path)
		}
		for _, x := range rl {
			str, ok := x.(string)
			if !ok {
				return nil, fmt.Errorf("schema %s: required must hold strings", path)
			}
			s.required = append(s.required, str)
		}
	}
	switch a := m["additionalProperties"].(type) {
	case nil:
	case bool:
		s.noAddl = !a
	default:
		c, err := compileNode(a, path+".additionalProperties")
		if err != nil {
			return nil, err
		}
		s.addl = c
	}
	if it, ok := m["items"]; ok {
		c, err := compileNode(it, path+"[]")
		if err != nil {
			return nil, err
		}
		s.items = c
	}
	if e, ok := m["enum"]; ok {
		el, ok := e.([]any)
		if !ok || len(el) == 0 {
			return nil, fmt.Errorf("schema %s: enum must be a non-empty list", path)
		}
		s.enum = el
	}
	if c, ok := m["const"]; ok {
		s.constVal, s.hasConst = c, true
	}
	var err error
	if s.min, err = numKey(m, "minimum", path); err != nil {
		return nil, err
	}
	if s.max, err = numKey(m, "maximum", path); err != nil {
		return nil, err
	}
	if s.exMin, err = numKey(m, "exclusiveMinimum", path); err != nil {
		return nil, err
	}
	if s.exMax, err = numKey(m, "exclusiveMaximum", path); err != nil {
		return nil, err
	}
	if s.minLen, err = intKey(m, "minLength", path); err != nil {
		return nil, err
	}
	if s.maxLen, err = intKey(m, "maxLength", path); err != nil {
		return nil, err
	}
	if s.minItems, err = intKey(m, "minItems", path); err != nil {
		return nil, err
	}
	if s.maxItems, err = intKey(m, "maxItems", path); err != nil {
		return nil, err
	}
	if p, ok := m["pattern"]; ok {
		str, ok := p.(string)
		if !ok {
			return nil, fmt.Errorf("schema %s: pattern must be a string", path)
		}
		if s.pattern, err = regexp.Compile(str); err != nil {
			return nil, fmt.Errorf("schema %s: pattern: %w", path, err)
		}
	}
	if a, ok := m["anyOf"]; ok {
		al, ok := a.([]any)
		if !ok || len(al) == 0 {
			return nil, fmt.Errorf("schema %s: anyOf must be a non-empty list", path)
		}
		for i, sub := range al {
			c, err := compileNode(sub, fmt.Sprintf("%s.anyOf[%d]", path, i))
			if err != nil {
				return nil, err
			}
			s.anyOf = append(s.anyOf, c)
		}
	}
	if l, ok := m[literalKey]; ok {
		str, _ := l.(string)
		if !slices.Contains([]string{"amount", "date", "text"}, str) {
			return nil, fmt.Errorf("schema %s: %s must be amount, date or text", path, literalKey)
		}
		if len(s.types) > 0 && !slices.Contains(s.types, "string") && !slices.Contains(s.types, "number") && !slices.Contains(s.types, "integer") {
			return nil, fmt.Errorf("schema %s: %s needs a string or number field", path, literalKey)
		}
		s.literal = str
	}
	return s, nil
}

func numKey(m map[string]any, k, path string) (*float64, error) {
	v, ok := m[k]
	if !ok {
		return nil, nil
	}
	n, ok := v.(json.Number)
	if !ok {
		return nil, fmt.Errorf("schema %s: %s must be a number", path, k)
	}
	f, err := n.Float64()
	return &f, err
}

func intKey(m map[string]any, k, path string) (*int, error) {
	f, err := numKey(m, k, path)
	if f == nil || err != nil {
		return nil, err
	}
	if *f != math.Trunc(*f) || *f < 0 {
		return nil, fmt.Errorf("schema %s: %s must be a non-negative integer", path, k)
	}
	i := int(*f)
	return &i, nil
}

// literalField is one value the model claims to have extracted from the input.
type literalField struct {
	path  string
	kind  string
	value any // string or json.Number
}

// validate checks v (decoded with UseNumber) against s and collects literal fields.
func (s *schema) validate(v any, path string, lits *[]literalField) error {
	if len(s.anyOf) > 0 {
		var firstErr error
		matched := false
		for _, alt := range s.anyOf {
			var l []literalField
			if err := alt.validate(v, path, &l); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			*lits = append(*lits, l...)
			matched = true
			break
		}
		if !matched {
			return fmt.Errorf("%s: matches no anyOf branch (%v)", path, firstErr)
		}
	}
	if len(s.types) > 0 && !slices.ContainsFunc(s.types, func(t string) bool { return isType(v, t) }) {
		return fmt.Errorf("%s: want %s, got %s", path, strings.Join(s.types, " or "), typeName(v))
	}
	if s.hasConst && !jsonEqual(v, s.constVal) {
		return fmt.Errorf("%s: want the constant %v", path, s.constVal)
	}
	if s.enum != nil && !slices.ContainsFunc(s.enum, func(e any) bool { return jsonEqual(v, e) }) {
		return fmt.Errorf("%s: %v is not one of the allowed values", path, v)
	}
	switch x := v.(type) {
	case map[string]any:
		for _, r := range s.required {
			if _, ok := x[r]; !ok {
				return fmt.Errorf("%s: missing %q", path, r)
			}
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			sub, ok := s.props[k]
			switch {
			case ok:
			case s.noAddl:
				return fmt.Errorf("%s: unexpected field %q", path, k)
			case s.addl != nil:
				sub = s.addl
			default:
				continue
			}
			if err := sub.validate(x[k], path+"."+k, lits); err != nil {
				return err
			}
		}
	case []any:
		if s.minItems != nil && len(x) < *s.minItems {
			return fmt.Errorf("%s: want at least %d items", path, *s.minItems)
		}
		if s.maxItems != nil && len(x) > *s.maxItems {
			return fmt.Errorf("%s: want at most %d items", path, *s.maxItems)
		}
		if s.items != nil {
			for i, it := range x {
				if err := s.items.validate(it, fmt.Sprintf("%s[%d]", path, i), lits); err != nil {
					return err
				}
			}
		}
	case string:
		n := len([]rune(x))
		if s.minLen != nil && n < *s.minLen {
			return fmt.Errorf("%s: shorter than %d", path, *s.minLen)
		}
		if s.maxLen != nil && n > *s.maxLen {
			return fmt.Errorf("%s: longer than %d", path, *s.maxLen)
		}
		if s.pattern != nil && !s.pattern.MatchString(x) {
			return fmt.Errorf("%s: does not match %s", path, s.pattern)
		}
		if s.literal != "" && strings.TrimSpace(x) != "" {
			*lits = append(*lits, literalField{path, s.literal, x})
		}
	case json.Number:
		f, _ := x.Float64()
		if s.min != nil && f < *s.min {
			return fmt.Errorf("%s: below %v", path, *s.min)
		}
		if s.max != nil && f > *s.max {
			return fmt.Errorf("%s: above %v", path, *s.max)
		}
		if s.exMin != nil && f <= *s.exMin {
			return fmt.Errorf("%s: not above %v", path, *s.exMin)
		}
		if s.exMax != nil && f >= *s.exMax {
			return fmt.Errorf("%s: not below %v", path, *s.exMax)
		}
		if s.literal != "" {
			*lits = append(*lits, literalField{path, s.literal, x})
		}
	}
	return nil
}

func isType(v any, t string) bool {
	switch t {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		f, err := n.Float64()
		return err == nil && f == math.Trunc(f) // 2.0 and 1e2 are integers too
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	}
	return false
}

func typeName(v any) string {
	switch v.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case json.Number:
		return "number"
	case bool:
		return "boolean"
	case nil:
		return "null"
	}
	return fmt.Sprintf("%T", v)
}

// jsonEqual compares two decoded JSON values; numbers compare by value at any depth.
func jsonEqual(a, b any) bool {
	ab, _ := json.Marshal(numbersByValue(a))
	bb, _ := json.Marshal(numbersByValue(b))
	return string(ab) == string(bb)
}

// numbersByValue replaces every json.Number with its float64 value, so 1, 1.0 and 1e0 marshal alike.
func numbersByValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, c := range x {
			out[k] = numbersByValue(c)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, c := range x {
			out[i] = numbersByValue(c)
		}
		return out
	}
	return v
}

// stripLiteral returns the schema without x-literal keys, for sending to a provider.
func stripLiteral(raw json.RawMessage) (json.RawMessage, error) { return stripKeys(raw, literalKey) }

// stripKeys removes keywords everywhere in a schema. The router still enforces them on the output.
func stripKeys(raw json.RawMessage, keys ...string) (json.RawMessage, error) {
	var v any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			for _, k := range keys {
				delete(t, k)
			}
			for k, c := range t {
				if k == "properties" {
					// Property names are not keywords: recurse into each property's schema only.
					if pm, ok := c.(map[string]any); ok {
						for _, sub := range pm {
							walk(sub)
						}
						continue
					}
				}
				walk(c)
			}
		case []any:
			for _, c := range t {
				walk(c)
			}
		}
	}
	walk(v)
	return json.Marshal(v)
}

// structuredWire is stripKeys for providers with Claude-style structured output (Anthropic, Bedrock).
// They reject an enum next to a type list ("Enum value 'cash' does not match declared type
// ['string','null']"), so a node with an enum loses its type: the enum alone says the same thing.
// The router still checks the answer against the full schema.
func structuredWire(raw json.RawMessage, keys ...string) (json.RawMessage, error) {
	stripped, err := stripKeys(raw, keys...)
	if err != nil {
		return nil, err
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(string(stripped)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			if _, ok := t["enum"]; ok {
				if _, list := t["type"].([]any); list {
					delete(t, "type")
				}
			}
			for k, c := range t {
				if k == "enum" || k == "const" {
					continue
				}
				if k == "properties" {
					if pm, ok := c.(map[string]any); ok {
						for _, sub := range pm {
							walk(sub)
						}
						continue
					}
				}
				walk(c)
			}
		case []any:
			for _, c := range t {
				walk(c)
			}
		}
	}
	walk(v)
	return json.Marshal(v)
}

// decodeJSON decodes with numbers kept exact.
func decodeJSON(b []byte) (any, error) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data after JSON value")
	}
	return v, nil
}
