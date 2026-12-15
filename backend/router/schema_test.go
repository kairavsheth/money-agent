package router

import (
	"encoding/json"
	"strings"
	"testing"
)

func uCompile(t *testing.T, s string) *schema {
	t.Helper()
	sc, err := compileSchema(json.RawMessage(s))
	if err != nil {
		t.Fatalf("compile %s: %v", s, err)
	}
	return sc
}

func uValidate(t *testing.T, sc *schema, doc string) ([]literalField, error) {
	t.Helper()
	v, err := decodeJSON([]byte(doc))
	if err != nil {
		t.Fatalf("decode %s: %v", doc, err)
	}
	var lits []literalField
	err = sc.validate(v, "$", &lits)
	return lits, err
}

func TestCompileSchemaRejects(t *testing.T) {
	cases := []struct{ name, schema, want string }{
		{"unsupported format", `{"type":"string","format":"date"}`, "format"},
		{"unsupported $ref", `{"$ref":"#/x"}`, "$ref"},
		{"unsupported oneOf", `{"oneOf":[{"type":"string"}]}`, "oneOf"},
		{"unsupported allOf", `{"allOf":[]}`, "allOf"},
		{"unsupported nested", `{"type":"object","properties":{"a":{"multipleOf":2}}}`, "$.a"},
		{"unsupported in items", `{"type":"array","items":{"uniqueItems":true}}`, "uniqueItems"},
		{"bad x-literal", `{"type":"string","x-literal":"money"}`, "x-literal"},
		{"x-literal not string", `{"type":"string","x-literal":5}`, "x-literal"},
		{"x-literal on boolean", `{"type":"boolean","x-literal":"text"}`, "x-literal"},
		{"x-literal on object", `{"type":"object","x-literal":"text"}`, "x-literal"},
		{"unknown type", `{"type":"float"}`, "unknown type"},
		{"type list non-string", `{"type":["string",1]}`, "type list"},
		{"type wrong kind", `{"type":5}`, "bad type"},
		{"not an object", `[1]`, "want an object"},
		{"invalid json", `{`, "schema"},
		{"properties not object", `{"properties":[]}`, "properties"},
		{"required not list", `{"required":"a"}`, "required"},
		{"required non-string", `{"required":[1]}`, "required"},
		{"enum empty", `{"enum":[]}`, "enum"},
		{"enum not list", `{"enum":"a"}`, "enum"},
		{"anyOf empty", `{"anyOf":[]}`, "anyOf"},
		{"anyOf bad branch", `{"anyOf":[{"nope":1}]}`, "nope"},
		{"minimum not number", `{"minimum":"1"}`, "minimum"},
		{"minLength negative", `{"minLength":-1}`, "minLength"},
		{"minLength fraction", `{"minLength":1.5}`, "minLength"},
		{"maxItems fraction", `{"maxItems":2.5}`, "maxItems"},
		{"pattern not string", `{"pattern":3}`, "pattern"},
		{"pattern invalid", `{"pattern":"("}`, "pattern"},
		{"additionalProperties bad", `{"additionalProperties":{"zzz":1}}`, "zzz"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := compileSchema(json.RawMessage(c.schema))
			if err == nil {
				t.Fatal("want an error")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q lacks %q", err, c.want)
			}
		})
	}
}

func TestCompileSchemaAccepts(t *testing.T) {
	for _, s := range []string{
		`{}`,
		`{"type":["string","null"],"description":"d","title":"t","examples":["a"],"$schema":"x","default":null}`,
		`{"x-literal":"amount"}`,
		`{"type":["number","null"],"x-literal":"amount"}`,
		`{"type":"integer","x-literal":"text"}`,
		`{"type":"object","additionalProperties":{"type":"string"}}`,
		`{"type":"object","additionalProperties":false}`,
		`{"anyOf":[{"type":"string"},{"type":"null"}]}`,
	} {
		if _, err := compileSchema(json.RawMessage(s)); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
}

func TestSchemaValidate(t *testing.T) {
	cases := []struct {
		name   string
		schema string
		doc    string
		want   string // "" valid, else substring of the error
	}{
		// types
		{"string ok", `{"type":"string"}`, `"a"`, ""},
		{"string got number", `{"type":"string"}`, `1`, "want string, got number"},
		{"number accepts int", `{"type":"number"}`, `3`, ""},
		{"number accepts float", `{"type":"number"}`, `3.5`, ""},
		{"number rejects string", `{"type":"number"}`, `"3"`, "want number"},
		{"integer accepts int", `{"type":"integer"}`, `3`, ""},
		{"integer rejects fraction", `{"type":"integer"}`, `3.5`, "want integer"},
		{"integer rejects string", `{"type":"integer"}`, `"3"`, "want integer"},
		{"boolean ok", `{"type":"boolean"}`, `true`, ""},
		{"boolean rejects string", `{"type":"boolean"}`, `"true"`, "want boolean"},
		{"null ok", `{"type":"null"}`, `null`, ""},
		{"null rejects zero", `{"type":"null"}`, `0`, "want null"},
		{"object rejects array", `{"type":"object"}`, `[]`, "want object, got array"},
		{"array rejects object", `{"type":"array"}`, `{}`, "want array, got object"},
		{"nullable string with null", `{"type":["string","null"]}`, `null`, ""},
		{"nullable string with string", `{"type":["string","null"]}`, `"x"`, ""},
		{"nullable string with number", `{"type":["string","null"]}`, `1`, "string or null"},
		{"integer or null", `{"type":["integer","null"]}`, `null`, ""},
		// required / properties
		{"required present", `{"type":"object","required":["a"]}`, `{"a":1}`, ""},
		{"required missing", `{"type":"object","required":["a"]}`, `{}`, `missing "a"`},
		{"required null counts as present", `{"type":"object","required":["a"]}`, `{"a":null}`, ""},
		{"property type fail", `{"properties":{"a":{"type":"string"}}}`, `{"a":1}`, "$.a"},
		{"extra fields allowed by default", `{"type":"object","properties":{"a":{"type":"string"}}}`, `{"a":"x","b":1}`, ""},
		{"additionalProperties false rejects", `{"type":"object","properties":{"a":{}},"additionalProperties":false}`, `{"a":1,"b":2}`, `unexpected field "b"`},
		{"additionalProperties false accepts known", `{"type":"object","properties":{"a":{}},"additionalProperties":false}`, `{"a":1}`, ""},
		{"additionalProperties schema ok", `{"additionalProperties":{"type":"number"}}`, `{"x":1,"y":2}`, ""},
		{"additionalProperties schema fail", `{"additionalProperties":{"type":"number"}}`, `{"x":1,"y":"no"}`, "$.y"},
		{"additionalProperties schema skips known", `{"properties":{"k":{"type":"string"}},"additionalProperties":{"type":"number"}}`, `{"k":"s","y":2}`, ""},
		// enum / const
		{"enum hit", `{"enum":["a","b"]}`, `"b"`, ""},
		{"enum miss", `{"enum":["a","b"]}`, `"c"`, "not one of"},
		{"enum numbers by value", `{"enum":[1,2]}`, `1.0`, ""},
		{"enum number miss", `{"enum":[1,2]}`, `3`, "not one of"},
		{"enum with null", `{"enum":["a",null]}`, `null`, ""},
		{"const hit", `{"const":"x"}`, `"x"`, ""},
		{"const miss", `{"const":"x"}`, `"y"`, "constant"},
		{"const number by value", `{"const":2}`, `2.0`, ""},
		{"const false", `{"const":false}`, `false`, ""},
		{"const false miss", `{"const":false}`, `true`, "constant"},
		// numeric bounds
		{"min ok", `{"minimum":5}`, `5`, ""},
		{"min fail", `{"minimum":5}`, `4.99`, "below"},
		{"max ok", `{"maximum":5}`, `5`, ""},
		{"max fail", `{"maximum":5}`, `5.01`, "above"},
		{"bounds ignored for strings", `{"minimum":5}`, `"1"`, ""},
		// strings
		{"minLength ok", `{"minLength":2}`, `"ab"`, ""},
		{"minLength fail", `{"minLength":3}`, `"ab"`, "shorter"},
		{"maxLength ok", `{"maxLength":2}`, `"ab"`, ""},
		{"maxLength fail", `{"maxLength":2}`, `"abc"`, "longer"},
		{"maxLength counts runes", `{"maxLength":3}`, `"日本語"`, ""},
		{"maxLength runes fail", `{"maxLength":2}`, `"日本語"`, "longer"},
		{"minLength counts runes", `{"minLength":3}`, `"日本語"`, ""},
		{"emoji is one rune", `{"maxLength":1}`, `"😀"`, ""},
		{"pattern ok", `{"pattern":"^[0-9]{4}$"}`, `"1234"`, ""},
		{"pattern fail", `{"pattern":"^[0-9]{4}$"}`, `"12a4"`, "does not match"},
		{"pattern unanchored", `{"pattern":"ab"}`, `"xaby"`, ""},
		// arrays
		{"items ok", `{"items":{"type":"integer"}}`, `[1,2,3]`, ""},
		{"items fail path", `{"items":{"type":"integer"}}`, `[1,"x"]`, "$[1]"},
		{"minItems ok", `{"minItems":2}`, `[1,2]`, ""},
		{"minItems fail", `{"minItems":2}`, `[1]`, "at least 2"},
		{"maxItems ok", `{"maxItems":1}`, `[1]`, ""},
		{"maxItems fail", `{"maxItems":1}`, `[1,2]`, "at most 1"},
		{"empty array ok", `{"items":{"type":"integer"}}`, `[]`, ""},
		// anyOf
		{"anyOf first", `{"anyOf":[{"type":"string"},{"type":"number"}]}`, `"a"`, ""},
		{"anyOf second", `{"anyOf":[{"type":"string"},{"type":"number"}]}`, `1`, ""},
		{"anyOf none", `{"anyOf":[{"type":"string"},{"type":"number"}]}`, `true`, "no anyOf branch"},
		{"anyOf with null", `{"anyOf":[{"type":"string"},{"type":"null"}]}`, `null`, ""},
		{"anyOf plus sibling constraint", `{"anyOf":[{"type":"string"},{"type":"number"}],"type":"string"}`, `1`, "want string"},
		// nested
		{"nested ok", `{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"array","items":{"type":"object","required":["c"]}}}}}}`, `{"a":{"b":[{"c":1}]}}`, ""},
		{"nested fail path", `{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"array","items":{"type":"object","required":["c"]}}}}}}`, `{"a":{"b":[{"c":1},{}]}}`, "$.a.b[1]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := uValidate(t, uCompile(t, c.schema), c.doc)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case c.want != "" && err == nil:
				t.Errorf("want error containing %q, got none", c.want)
			case c.want != "" && !strings.Contains(err.Error(), c.want):
				t.Errorf("error %q lacks %q", err, c.want)
			}
		})
	}
}

func TestSchemaIntegerAcceptsWholeFloat(t *testing.T) {
	if _, err := uValidate(t, uCompile(t, `{"type":"integer"}`), `2.0`); err != nil {
		t.Error(err)
	}
}

func TestSchemaLiteralCollection(t *testing.T) {
	sc := uCompile(t, `{
	  "type":"object",
	  "properties":{
	    "amount":{"type":"number","x-literal":"amount"},
	    "date":{"type":["string","null"],"x-literal":"date"},
	    "who":{"type":"string","x-literal":"text"},
	    "note":{"type":"string"},
	    "lines":{"type":"array","items":{"type":"object","properties":{"amt":{"type":"string","x-literal":"amount"}}}},
	    "either":{"anyOf":[{"type":"string","x-literal":"text"},{"type":"null"}]}
	  }}`)
	lits, err := uValidate(t, sc, `{"amount":12.5,"date":"2026-12-03","who":"Zomato","note":"free","lines":[{"amt":"1,0"},{"amt":"2"}],"either":"hi"}`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, l := range lits {
		got[l.path] = l.kind
	}
	want := map[string]string{
		"$.amount": "amount", "$.date": "date", "$.who": "text",
		"$.lines[0].amt": "amount", "$.lines[1].amt": "amount", "$.either": "text",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: kind %q, want %q", k, got[k], v)
		}
	}
	for _, l := range lits {
		if l.path == "$.amount" {
			if n, ok := l.value.(json.Number); !ok || n.String() != "12.5" {
				t.Errorf("amount value %#v", l.value)
			}
		}
	}
}

func TestSchemaLiteralSkips(t *testing.T) {
	sc := uCompile(t, `{"type":"object","properties":{
	  "a":{"type":["string","null"],"x-literal":"text"},
	  "b":{"type":"string","x-literal":"text"}}}`)
	lits, err := uValidate(t, sc, `{"a":null,"b":"   "}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(lits) != 0 {
		t.Errorf("null and blank values need no literal check, got %v", lits)
	}
}

func TestSchemaAnyOfDiscardsFailedBranchLiterals(t *testing.T) {
	sc := uCompile(t, `{"anyOf":[
	  {"type":"object","required":["z"],"properties":{"a":{"type":"string","x-literal":"text"}}},
	  {"type":"object","properties":{"b":{"type":"string","x-literal":"amount"}}}]}`)
	lits, err := uValidate(t, sc, `{"a":"x","b":"5"}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(lits) != 1 || lits[0].path != "$.b" {
		t.Errorf("lits = %v", lits)
	}
}

func uWalkKey(v any, key string) bool {
	switch t := v.(type) {
	case map[string]any:
		if _, ok := t[key]; ok {
			return true
		}
		for _, c := range t {
			if uWalkKey(c, key) {
				return true
			}
		}
	case []any:
		for _, c := range t {
			if uWalkKey(c, key) {
				return true
			}
		}
	}
	return false
}

func TestStripLiteral(t *testing.T) {
	in := `{"type":"object","x-literal":"text","required":["a"],"properties":{
	  "a":{"type":"number","x-literal":"amount","minimum":0},
	  "l":{"type":"array","items":{"type":"string","x-literal":"date","description":"d"}},
	  "u":{"anyOf":[{"type":"string","x-literal":"text"},{"type":"null"}]}},
	  "additionalProperties":false}`
	out, err := stripLiteral(json.RawMessage(in))
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeJSON(out)
	if err != nil {
		t.Fatal(err)
	}
	if uWalkKey(got, "x-literal") {
		t.Fatalf("x-literal remains: %s", out)
	}
	orig, _ := decodeJSON([]byte(in))
	delete(orig.(map[string]any), "x-literal")
	// everything else survives: compare after removing x-literal from the original too.
	var strip func(any)
	strip = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			delete(t, "x-literal")
			for _, c := range t {
				strip(c)
			}
		case []any:
			for _, c := range t {
				strip(c)
			}
		}
	}
	strip(orig)
	a, _ := json.Marshal(orig)
	b, _ := json.Marshal(got)
	if string(a) != string(b) {
		t.Errorf("stripped schema changed more than x-literal:\n%s\n%s", a, b)
	}
	// numbers stay exact
	out, err = stripLiteral(json.RawMessage(`{"minimum":12345678901234567890}`))
	if err != nil || !strings.Contains(string(out), "12345678901234567890") {
		t.Errorf("number not preserved: %s %v", out, err)
	}
	if _, err := stripLiteral(json.RawMessage(`{`)); err == nil {
		t.Error("want error for invalid JSON")
	}
}

func TestDecodeJSON(t *testing.T) {
	good := []string{`{"a":1}`, ` {"a":1} `, "{\"a\":1}\n", `[1,2]`, `"s"`, `null`, `1.50`}
	for _, g := range good {
		if _, err := decodeJSON([]byte(g)); err != nil {
			t.Errorf("%q: %v", g, err)
		}
	}
	bad := []string{`{"a":1} {"b":2}`, `{"a":1} x`, `{"a":1}[]`, ``, `{`, `{"a":1},`, `1 2`}
	for _, b := range bad {
		if _, err := decodeJSON([]byte(b)); err == nil {
			t.Errorf("%q: want error", b)
		}
	}
	v, err := decodeJSON([]byte(`{"n":1.50}`))
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := v.(map[string]any)["n"].(json.Number); !ok || n.String() != "1.50" {
		t.Errorf("number not kept exact: %#v", v)
	}
}

func TestDecodeJSONTrailingCloser(t *testing.T) {
	for _, b := range []string{`{"a":1}}`, `{"a":1}]`} {
		if _, err := decodeJSON([]byte(b)); err == nil {
			t.Errorf("%q: want error", b)
		}
	}
}

func TestExclusiveBounds(t *testing.T) {
	s, err := compileSchema(json.RawMessage(`{"type":"object","properties":{"rupees":{"type":"number","exclusiveMinimum":0,"exclusiveMaximum":100}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for in, ok := range map[string]bool{`{"rupees": 5}`: true, `{"rupees": 0}`: false, `{"rupees": 100}`: false, `{"rupees": -1}`: false} {
		var v any
		dec := json.NewDecoder(strings.NewReader(in))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		var lits []literalField
		if err := s.validate(v, "$", &lits); (err == nil) != ok {
			t.Errorf("%s: err %v, want ok=%v", in, err, ok)
		}
	}
}

func TestStructuredWireDropsTypeBesideEnum(t *testing.T) {
	in := json.RawMessage(`{"type":"object","properties":{"paid_with":{"type":["string","null"],"enum":["cash","account",null]},
"intent":{"type":"string","enum":["a","b"]},"n":{"type":"number","minimum":0},"type":{"type":["string","null"]}}}`)
	out, err := structuredWire(in, "minimum")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatal(err)
	}
	if _, ok := v.Properties["paid_with"]["type"]; ok {
		t.Errorf("paid_with keeps its type list next to the enum: %s", out)
	}
	if v.Properties["intent"]["type"] != "string" {
		t.Errorf("a single type next to an enum is fine and stays: %s", out)
	}
	if _, ok := v.Properties["n"]["minimum"]; ok {
		t.Errorf("minimum not stripped: %s", out)
	}
	if _, ok := v.Properties["type"]["type"]; !ok {
		t.Errorf("a property named type without an enum keeps its type: %s", out)
	}
}
