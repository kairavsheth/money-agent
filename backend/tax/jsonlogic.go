package tax

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// A small JSONLogic evaluator for the tier-2 tax predicates (cg.classify, cg.deemed_short_term).
// Only the operators a predicate over instrument facts needs are supported; anything else is an
// error, so an approved rule that uses an unsupported operator fails loudly instead of answering
// wrong. Supported: var, missing, ==, ===, !=, !==, <, <=, >, >= (including the three-argument
// "between" forms), and, or, !, !!, if (and its alias ?:), in, cat.
//
// Values are JSON values: nil, bool, float64, string, []any, map[string]any. Numbers here are
// percentages and flags, never money.

func evalLogic(rule any, data map[string]any) (any, error) {
	switch r := rule.(type) {
	case map[string]any:
		if len(r) != 1 {
			return nil, fmt.Errorf("jsonlogic: an operation must have exactly one key, got %d", len(r))
		}
		for op, raw := range r {
			args, ok := raw.([]any)
			if !ok {
				args = []any{raw}
			}
			return apply(op, args, data)
		}
	case []any:
		out := make([]any, len(r))
		for i, x := range r {
			v, err := evalLogic(x, data)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	}
	return rule, nil
}

func apply(op string, args []any, data map[string]any) (any, error) {
	// Short-circuit operators evaluate their own arguments.
	switch op {
	case "and", "or":
		var last any = op == "and"
		for _, a := range args {
			v, err := evalLogic(a, data)
			if err != nil {
				return nil, err
			}
			last = v
			if truthy(v) != (op == "and") {
				return v, nil
			}
		}
		return last, nil
	case "if", "?:":
		i := 0
		for ; i+1 < len(args); i += 2 {
			c, err := evalLogic(args[i], data)
			if err != nil {
				return nil, err
			}
			if truthy(c) {
				return evalLogic(args[i+1], data)
			}
		}
		if i < len(args) {
			return evalLogic(args[i], data)
		}
		return nil, nil
	}
	vals := make([]any, len(args))
	for i, a := range args {
		v, err := evalLogic(a, data)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	switch op {
	case "var":
		if len(vals) == 0 {
			return data, nil
		}
		v, ok := lookup(data, vals[0])
		if !ok && len(vals) > 1 {
			return vals[1], nil
		}
		return v, nil
	case "missing":
		var out []any
		for _, k := range vals {
			if v, ok := lookup(data, k); !ok || v == nil || v == "" {
				out = append(out, k)
			}
		}
		if out == nil {
			out = []any{}
		}
		return out, nil
	case "==", "!=":
		if len(vals) != 2 {
			return nil, fmt.Errorf("jsonlogic: %s takes 2 arguments", op)
		}
		eq := looseEqual(vals[0], vals[1])
		return eq == (op == "=="), nil
	case "===", "!==":
		if len(vals) != 2 {
			return nil, fmt.Errorf("jsonlogic: %s takes 2 arguments", op)
		}
		eq := strictEqual(vals[0], vals[1])
		return eq == (op == "==="), nil
	case "<", "<=", ">", ">=":
		if len(vals) != 2 && !(len(vals) == 3 && (op == "<" || op == "<=")) {
			return nil, fmt.Errorf("jsonlogic: %s takes 2 arguments (or 3 for between)", op)
		}
		for i := 0; i+1 < len(vals); i++ {
			ok, err := compare(op, vals[i], vals[i+1])
			if err != nil {
				return nil, err
			}
			if !ok {
				return false, nil
			}
		}
		return true, nil
	case "!":
		if len(vals) != 1 {
			return nil, fmt.Errorf("jsonlogic: ! takes 1 argument")
		}
		return !truthy(vals[0]), nil
	case "!!":
		if len(vals) != 1 {
			return nil, fmt.Errorf("jsonlogic: !! takes 1 argument")
		}
		return truthy(vals[0]), nil
	case "in":
		if len(vals) != 2 {
			return nil, fmt.Errorf("jsonlogic: in takes 2 arguments")
		}
		switch hay := vals[1].(type) {
		case string:
			s, ok := vals[0].(string)
			return ok && strings.Contains(hay, s), nil
		case []any:
			for _, x := range hay {
				if strictEqual(x, vals[0]) {
					return true, nil
				}
			}
			return false, nil
		}
		return false, nil
	case "cat":
		var b strings.Builder
		for _, v := range vals {
			b.WriteString(toString(v))
		}
		return b.String(), nil
	}
	return nil, fmt.Errorf("jsonlogic: unsupported operator %q", op)
}

func lookup(data map[string]any, key any) (any, bool) {
	k := toString(key)
	if k == "" {
		return data, true
	}
	var cur any = data
	for _, part := range strings.Split(k, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	}
	return true
}

func toString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func toNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case nil:
		return 0, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

func strictEqual(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case float64:
		y, ok := b.(float64)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	}
	return false
}

func looseEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if sa, ok := a.(string); ok {
		if sb, ok := b.(string); ok {
			return sa == sb
		}
	}
	x, ok1 := toNumber(a)
	y, ok2 := toNumber(b)
	return ok1 && ok2 && x == y
}

// compare orders numbers numerically and two strings lexically (ISO dates compare as strings).
func compare(op string, a, b any) (bool, error) {
	if sa, ok := a.(string); ok {
		if sb, ok := b.(string); ok {
			c := strings.Compare(sa, sb)
			return cmpOK(op, float64(c), 0), nil
		}
	}
	x, ok1 := toNumber(a)
	y, ok2 := toNumber(b)
	if !ok1 || !ok2 {
		return false, fmt.Errorf("jsonlogic: cannot compare %v and %v", a, b)
	}
	return cmpOK(op, x, y), nil
}

func cmpOK(op string, x, y float64) bool {
	switch op {
	case "<":
		return x < y
	case "<=":
		return x <= y
	case ">":
		return x > y
	}
	return x >= y
}
