package database

import (
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestNormalizeRecordFieldTypes(t *testing.T) {
	tests := []struct {
		name  string
		field string
		valid string
		want  string
		wrong []string
	}{
		{"string", `{"type":"string","min_length":1,"max_length":2}`, `"é🤍"`, `"é🤍"`, []string{`1`, `""`, `"abc"`}},
		{"integer", `{"type":"integer","minimum":-9,"maximum":10}`, `-9`, `-9`, []string{`"9"`, `9.0`, `9e0`, `11`, `-10`, `9223372036854775808`}},
		{"decimal", `{"type":"decimal","precision":18,"scale":2,"minimum":0.01,"maximum":9007199254740992.01}`, `9007199254740992.01`, `9007199254740992.01`, []string{`9007199254740992.02`, `0.001`, `10000000000000000.00`, `1e2`, `"1.00"`}},
		{"fractional decimal", `{"type":"decimal","precision":2,"scale":2}`, `0.01`, `0.01`, []string{`1`, `-0.001`}},
		{"boolean", `{"type":"boolean"}`, `true`, `true`, []string{`"true"`, `1`, "\u00a0true"}},
		{"timestamp", `{"type":"timestamp"}`, `"2026-12-09T13:15:00.123-05:00"`, `"2026-12-09T18:15:00.123Z"`, []string{`"2026-12-09"`, `"2026-12-09T13:15:00+24:00"`, `"2026-12-09T13:15:00,123Z"`}},
		{"uuid", `{"type":"uuid"}`, `"4487b5cb-4141-4ce2-8026-02f44db42575"`, `"4487b5cb-4141-4ce2-8026-02f44db42575"`, []string{`"4487B5CB-4141-4CE2-8026-02F44DB42575"`, `"4487b5cb41414ce2802602f44db42575"`, `"not-a-uuid"`}},
		{"json", `{"type":"json"}`, `{"value":[1,true,null]}`, `{"value":[1,true,null]}`, []string{`[true,`, `true false`}},
		{"reference", `{"type":"reference","reference_collection":"4487b5cb-4141-4ce2-8026-02f44db42575"}`, `"ca2275d1-95ba-4531-8fee-c8ecb1b7ff11"`, `"ca2275d1-95ba-4531-8fee-c8ecb1b7ff11"`, []string{`"not-a-uuid"`, `{"project_id":"other"}`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema, err := DecodeCollectionSchema([]byte(`{"fields":{"value":` + tt.field + `}}`))
			if err != nil {
				t.Fatalf("DecodeCollectionSchema: %v", err)
			}
			data, err := NormalizeRecordData(schema, map[string]json.RawMessage{"value": json.RawMessage(tt.valid)})
			if err != nil || string(data["value"]) != tt.want {
				t.Fatalf("NormalizeRecordData = %s, %v, want %s", data["value"], err, tt.want)
			}
			for _, value := range tt.wrong {
				if _, err := NormalizeRecordData(schema, map[string]json.RawMessage{"value": json.RawMessage(value)}); !errors.Is(err, ErrInvalid) {
					t.Errorf("NormalizeRecordData accepted %s: %v", value, err)
				}
			}
		})
	}
}

func TestNormalizeRecordDataRequiredNullableDefaultsAndEnum(t *testing.T) {
	schema, err := DecodeCollectionSchema([]byte(`{"fields":{
		"required_value":{"type":"string","required":true},
		"nullable_value":{"type":"boolean","required":true,"nullable":true},
		"count":{"type":"integer","required":true,"default":3,"enum":[3,9]},
		"optional_value":{"type":"string"}
	}}`))
	if err != nil {
		t.Fatal(err)
	}
	input := map[string]json.RawMessage{"required_value": json.RawMessage(`"yes"`), "nullable_value": json.RawMessage(`null`)}
	got, err := NormalizeRecordData(schema, input)
	want := map[string]json.RawMessage{"required_value": json.RawMessage(`"yes"`), "nullable_value": json.RawMessage(`null`), "count": json.RawMessage(`3`)}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeRecordData = %s, %v, want %s", got, err, want)
	}
	got["count"][0] = '9'
	if string(schema.Fields["count"].Default) != "3" || len(input) != 2 {
		t.Fatal("normalization changed its inputs")
	}
	for _, invalid := range []map[string]json.RawMessage{
		{"nullable_value": json.RawMessage(`null`)},
		{"required_value": json.RawMessage(`"x"`)},
		{"required_value": json.RawMessage(`null`), "nullable_value": json.RawMessage(`null`)},
		{"required_value": json.RawMessage(`"x"`), "nullable_value": json.RawMessage(`null`), "optional_value": json.RawMessage(`null`)},
		{"required_value": json.RawMessage(`"x"`), "nullable_value": json.RawMessage(`null`), "count": json.RawMessage(`4`)},
		{"required_value": json.RawMessage(`"x"`), "nullable_value": json.RawMessage(`null`), "unknown": json.RawMessage(`"x"`)},
		{"required_value": json.RawMessage(`"x"`), "nullable_value": json.RawMessage(`null`), "version": json.RawMessage(`1`)},
	} {
		if _, err := NormalizeRecordData(schema, invalid); !errors.Is(err, ErrInvalid) {
			t.Errorf("NormalizeRecordData accepted %v: %v", invalid, err)
		}
	}
}

func TestDecodeCollectionSchemaRejectsMalformedSchemas(t *testing.T) {
	for _, source := range []string{
		`null`,
		`{}`,
		`{"fields":null}`,
		`{"fields":{}} {}`,
		`{"fields":{},"unknown":true}`,
		`{"fields":{},"fields":{}}`,
		`{"Fields":{}}`,
		`{"fields":{"value":{"type":"undefined"}}}`,
		`{"fields":{"value":{"type":"decimal","scale":1}}}`,
		`{"fields":{"value":{"type":"decimal","precision":1,"scale":2}}}`,
		`{"fields":{"value":{"type":"reference","reference_collection":"missing"}}}`,
		`{"fields":{"value":{"type":"string","precision":1}}}`,
		`{"fields":{"value":{"type":"boolean","default":"false"}}}`,
		`{"fields":{"value":{"type":"boolean","required":null}}}`,
		`{"fields":{"value":{"type":"json","default":null}}}`,
		`{"fields":{"value":{"type":"integer","minimum":2,"maximum":1}}}`,
		`{"fields":{"value":{"type":"string","min_length":0,"max_length":-1}}}`,
		`{"fields":{"value":{"type":"boolean","unknown":true}}}`,
		`{"fields":{"value":{"type":"string","type":"boolean"}}}`,
		`{"fields":{"value":{"type":"boolean"},"value":{"type":"string"}}}`,
		`{"fields":{},"indexes":[{"name":"by_value","fields":["value"]}]}`,
		`{"fields":{"value":{"type":"boolean"}},"indexes":[{"name":"by_value","fields":["value","value"]}]}`,
		`{"fields":{"value":{"type":"boolean"}},"indexes":[{"name":"by_value","fields":["value"]},{"name":"by_value","fields":["value"]}]}`,
	} {
		if _, err := DecodeCollectionSchema([]byte(source)); !errors.Is(err, ErrInvalid) {
			t.Errorf("DecodeCollectionSchema accepted %s: %v", source, err)
		}
	}
	for _, name := range []string{"id", "project_id", "collection_id", "version", "schema_version", "created_at", "updated_at", "data", "not a field"} {
		source := `{"fields":{"` + name + `":{"type":"string"}}}`
		if _, err := DecodeCollectionSchema([]byte(source)); !errors.Is(err, ErrInvalid) {
			t.Errorf("DecodeCollectionSchema accepted reserved or invalid name %q: %v", name, err)
		}
	}
}

func TestCollectionSchemaLimits(t *testing.T) {
	if _, err := DecodeCollectionSchema([]byte(`{"fields":{}}` + strings.Repeat(" ", 32*1024))); !errors.Is(err, ErrInvalid) {
		t.Fatalf("DecodeCollectionSchema accepted oversized JSON: %v", err)
	}
	schema := CollectionSchema{Fields: map[string]Field{}}
	for i := 0; i < 129; i++ {
		schema.Fields["field"+string(rune('a'+i/26))+string(rune('a'+i%26))] = Field{Type: FieldType("string")}
	}
	if err := ValidateCollectionSchema(schema); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ValidateCollectionSchema accepted 129 fields: %v", err)
	}
	schema.Fields = map[string]Field{"value": {Type: FieldType("string")}}
	for i := 0; i < 33; i++ {
		schema.Indexes = append(schema.Indexes, Index{Name: "index" + string(rune('a'+i/26)) + string(rune('a'+i%26)), Fields: []string{"value"}})
	}
	if err := ValidateCollectionSchema(schema); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ValidateCollectionSchema accepted 33 indexes: %v", err)
	}
	schema.Indexes = schema.Indexes[:32]
	if err := ValidateCollectionSchema(schema); err != nil {
		t.Fatalf("ValidateCollectionSchema rejected 32 valid indexes: %v", err)
	}
	schema.Fields["value"] = Field{Type: FieldType("string"), Default: json.RawMessage(`"` + strings.Repeat("x", 32*1024) + `"`)}
	if err := ValidateCollectionSchema(schema); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ValidateCollectionSchema accepted oversized typed schema: %v", err)
	}
}

func TestSchemaAndRecordJSONNestingLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		depth   int
		wantErr error
	}{
		{"largest accepted depth", 1000, nil},
		{"first rejected depth", 1001, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A schema default is enclosed by the schema, fields, and field
			// objects. A record value is enclosed by the record data object.
			typed := CollectionSchema{Fields: map[string]Field{
				"value": {Type: FieldTypeJSON, Default: nestedJSON(tc.depth - 3)},
			}}
			raw, err := json.Marshal(typed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeCollectionSchema(raw); !errors.Is(err, tc.wantErr) {
				t.Errorf("DecodeCollectionSchema at depth %d: got %v, want %v", tc.depth, err, tc.wantErr)
			}
			if err := ValidateCollectionSchema(typed); !errors.Is(err, tc.wantErr) {
				t.Errorf("ValidateCollectionSchema at depth %d: got %v, want %v", tc.depth, err, tc.wantErr)
			}
			_, err = NormalizeRecordData(typed, map[string]json.RawMessage{"value": nestedJSON(tc.depth - 1)})
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("NormalizeRecordData at depth %d: got %v, want %v", tc.depth, err, tc.wantErr)
			}
		})
	}
}

func nestedJSON(depth int) json.RawMessage {
	// Quoted containers and escaped quotes/backslashes do not add depth.
	return json.RawMessage(strings.Repeat("[", depth) + `"\"{[\\ \\\"]}\""` + strings.Repeat("]", depth))
}

func TestNormalizeRecordEnumComparisons(t *testing.T) {
	for _, tc := range []struct {
		name     string
		field    Field
		accepted json.RawMessage
		rejected json.RawMessage
	}{
		{
			"string escapes",
			Field{Type: FieldTypeString, Nullable: true, Enum: []json.RawMessage{json.RawMessage(`null`), json.RawMessage(`"\u0062"`)}},
			json.RawMessage(`"b"`),
			json.RawMessage(`""`),
		},
		{
			"JSON object equality",
			Field{Type: FieldTypeJSON, Enum: []json.RawMessage{json.RawMessage(`{"a":1,"z":[true,"b"]}`)}},
			json.RawMessage(`{"z":[true,"\u0062"],"a":1}`),
			json.RawMessage(`{"a":1,"z":[true,"c"]}`),
		},
		{
			"JSON number precision",
			Field{Type: FieldTypeJSON, Enum: []json.RawMessage{json.RawMessage(`{"value":9007199254740992}`)}},
			json.RawMessage(`{"value":9007199254740992}`),
			json.RawMessage(`{"value":9007199254740993}`),
		},
		{
			"exact decimal equality",
			Field{Type: FieldTypeDecimal, Precision: 4, Scale: 2, Enum: []json.RawMessage{json.RawMessage(`1.0`)}},
			json.RawMessage(`1.00`),
			json.RawMessage(`1.01`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := CollectionSchema{Fields: map[string]Field{"value": tc.field}}
			if err := ValidateCollectionSchema(schema); err != nil {
				t.Fatal(err)
			}
			if _, err := NormalizeRecordData(schema, map[string]json.RawMessage{"value": tc.accepted}); err != nil {
				t.Fatalf("valid enum comparison failed: %v", err)
			}
			if _, err := NormalizeRecordData(schema, map[string]json.RawMessage{"value": tc.rejected}); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid enum comparison: %v", err)
			}
		})
	}
}

func BenchmarkNormalizeRecordEnum(b *testing.B) {
	for _, kind := range []FieldType{FieldTypeString, FieldTypeJSON} {
		b.Run(string(kind), func(b *testing.B) {
			toValue := func(value string) json.RawMessage {
				if kind == FieldTypeJSON {
					return json.RawMessage(`{"text":` + strconv.Quote(value) + `}`)
				}
				return json.RawMessage(strconv.Quote(value))
			}
			options := make([]json.RawMessage, 512)
			for i := range options {
				options[i] = toValue(strconv.Itoa(i))
			}
			schema := CollectionSchema{Fields: map[string]Field{"value": {Type: kind, Enum: options}}}
			if err := ValidateCollectionSchema(schema); err != nil {
				b.Fatal(err)
			}
			data := map[string]json.RawMessage{"value": toValue(strings.Repeat("x", 96*1024))}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := NormalizeRecordData(schema, data); !errors.Is(err, ErrInvalid) {
					b.Fatalf("expected enum mismatch, got %v", err)
				}
			}
		})
	}
}

func TestNormalizeRecordDataRejectsOversizedValue(t *testing.T) {
	schema := CollectionSchema{Fields: map[string]Field{"value": {Type: FieldType("string")}}}
	raw := json.RawMessage(`"` + strings.Repeat("x", 256*1024) + `"`)
	if _, err := NormalizeRecordData(schema, map[string]json.RawMessage{"value": raw}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("NormalizeRecordData accepted oversized record: %v", err)
	}
}
