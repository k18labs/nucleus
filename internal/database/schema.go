// Package database defines collection schemas and project-scoped record storage.
package database

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	MaxSchemaBytes      = 32 * 1024
	maxSchemaFields     = 128
	maxSchemaIndexes    = 32
	maxDecimalPrecision = 1000
	maxIdentifierBytes  = 64
	// Match the nesting limit of the SQLite json_valid storage checks.
	maxJSONDepth = 1000
)

type FieldType string

const (
	FieldTypeString    FieldType = "string"
	FieldTypeInteger   FieldType = "integer"
	FieldTypeDecimal   FieldType = "decimal"
	FieldTypeBoolean   FieldType = "boolean"
	FieldTypeTimestamp FieldType = "timestamp"
	FieldTypeUUID      FieldType = "uuid"
	FieldTypeJSON      FieldType = "json"
	FieldTypeReference FieldType = "reference"
)

type Field struct {
	Type                FieldType         `json:"type"`
	Required            bool              `json:"required,omitempty"`
	Nullable            bool              `json:"nullable,omitempty"`
	Default             json.RawMessage   `json:"default,omitempty"`
	Precision           int               `json:"precision,omitempty"`
	Scale               int               `json:"scale,omitempty"`
	ReferenceCollection string            `json:"reference_collection,omitempty"`
	MinLength           *int              `json:"min_length,omitempty"`
	MaxLength           *int              `json:"max_length,omitempty"`
	Minimum             json.RawMessage   `json:"minimum,omitempty"`
	Maximum             json.RawMessage   `json:"maximum,omitempty"`
	Enum                []json.RawMessage `json:"enum,omitempty"`
}

// Index declares reviewed field metadata. SQLite uses its repository indexes
// for lookups and does not turn this metadata into user-defined SQL.
type Index struct {
	Name   string   `json:"name"`
	Fields []string `json:"fields"`
	Unique bool     `json:"unique,omitempty"`
}

type CollectionSchema struct {
	Fields  map[string]Field `json:"fields"`
	Indexes []Index          `json:"indexes,omitempty"`
}

var (
	identifierPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	decimalPattern    = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)
	timestampPattern  = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)
)

// DecodeCollectionSchema parses a bounded JSON object with exact property
// names, then validates types, constraints, defaults, and index metadata.
func DecodeCollectionSchema(data []byte) (CollectionSchema, error) {
	schema, err := decodeCollectionSchema(data)
	if err != nil {
		return CollectionSchema{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return schema, nil
}

func decodeCollectionSchema(data []byte) (CollectionSchema, error) {
	if len(data) > MaxSchemaBytes || !utf8.Valid(data) {
		return CollectionSchema{}, fmt.Errorf("schema must be valid UTF-8 and at most %d bytes", MaxSchemaBytes)
	}
	if err := checkJSONDepth(data); err != nil {
		return CollectionSchema{}, err
	}
	object, err := decodeObject(data, 2)
	if err != nil {
		return CollectionSchema{}, fmt.Errorf("decode schema: %w", err)
	}
	if err := checkProperties(object, "fields", "indexes"); err != nil {
		return CollectionSchema{}, err
	}
	rawFields, err := decodeObject(object["fields"], maxSchemaFields)
	if err != nil {
		return CollectionSchema{}, fmt.Errorf("decode schema fields: %w", err)
	}
	schema := CollectionSchema{Fields: make(map[string]Field, len(rawFields))}
	for name, raw := range rawFields {
		var field Field
		properties, err := decodeObject(raw, 12)
		if err == nil {
			err = checkProperties(properties, "type", "required", "nullable", "default", "precision", "scale", "reference_collection", "min_length", "max_length", "minimum", "maximum", "enum")
		}
		if err == nil {
			err = json.Unmarshal(raw, &field)
		}
		if err == nil {
			err = checkFieldProperties(field.Type, properties)
		}
		if err != nil {
			return CollectionSchema{}, fmt.Errorf("decode field %q: %w", boundedName(name), err)
		}
		schema.Fields[name] = field
	}
	if raw, ok := object["indexes"]; ok {
		var indexes []json.RawMessage
		if err := json.Unmarshal(raw, &indexes); err != nil {
			return CollectionSchema{}, fmt.Errorf("decode schema indexes: %w", err)
		}
		if len(indexes) > maxSchemaIndexes {
			return CollectionSchema{}, fmt.Errorf("schema may define at most %d indexes", maxSchemaIndexes)
		}
		for _, raw := range indexes {
			properties, err := decodeObject(raw, 3)
			if err != nil {
				return CollectionSchema{}, fmt.Errorf("decode index: %w", err)
			}
			if err := checkProperties(properties, "name", "fields", "unique"); err != nil {
				return CollectionSchema{}, fmt.Errorf("decode index: %w", err)
			}
			var index Index
			if err := json.Unmarshal(raw, &index); err != nil {
				return CollectionSchema{}, fmt.Errorf("decode index: %w", err)
			}
			schema.Indexes = append(schema.Indexes, index)
		}
	}
	if err := validateSchema(schema); err != nil {
		return CollectionSchema{}, err
	}
	return schema, nil
}

// checkJSONDepth counts containers in the whole document, including the
// enclosing object. The decoder or encoder handles JSON syntax validation.
func checkJSONDepth(raw []byte) error {
	depth := 0
	inString := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inString {
			switch c {
			case '\\':
				i++
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > maxJSONDepth {
				return fmt.Errorf("JSON exceeds %d nesting levels", maxJSONDepth)
			}
		case '}', ']':
			depth--
		}
	}
	return nil
}

func decodeObject(raw []byte, maxProperties int) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("expected a JSON object")
	}
	values := make(map[string]json.RawMessage)
	for decoder.More() {
		if len(values) == maxProperties {
			return nil, fmt.Errorf("object may contain at most %d properties", maxProperties)
		}
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, errors.New("expected a JSON property name")
		}
		if _, duplicate := values[key]; duplicate {
			return nil, fmt.Errorf("duplicate property %q", boundedName(key))
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		values[key] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, errors.New("expected a complete JSON object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("trailing content after JSON object")
	}
	return values, nil
}

func checkProperties(object map[string]json.RawMessage, allowed ...string) error {
	for key, raw := range object {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("unknown property %q", boundedName(key))
		}
		if key != "default" && bytes.Equal(raw, []byte("null")) {
			return fmt.Errorf("property %q must not be null", key)
		}
	}
	return nil
}

func checkFieldProperties(kind FieldType, properties map[string]json.RawMessage) error {
	for key := range properties {
		switch key {
		case "precision", "scale":
			if kind != FieldTypeDecimal {
				return fmt.Errorf("%s requires a decimal field", key)
			}
		case "reference_collection":
			if kind != FieldTypeReference {
				return errors.New("reference_collection requires a reference field")
			}
		}
	}
	return nil
}

// ValidateCollectionSchema applies the same limits and field rules to a typed
// schema before it is stored.
func ValidateCollectionSchema(schema CollectionSchema) error {
	_, err := encodeCollectionSchema(schema)
	return err
}

func encodeCollectionSchema(schema CollectionSchema) ([]byte, error) {
	if schema.Fields == nil {
		schema.Fields = map[string]Field{}
	}
	if err := validateSchema(schema); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	data, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("%w: encode collection schema: %v", ErrInvalid, err)
	}
	if len(data) > MaxSchemaBytes {
		return nil, fmt.Errorf("%w: schema exceeds %d bytes", ErrInvalid, MaxSchemaBytes)
	}
	if err := checkJSONDepth(data); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return data, nil
}

func validateSchema(schema CollectionSchema) error {
	if len(schema.Fields) > maxSchemaFields || len(schema.Indexes) > maxSchemaIndexes {
		return fmt.Errorf("schema allows up to %d fields and %d indexes", maxSchemaFields, maxSchemaIndexes)
	}
	schemaValueBytes := 0
	for name, field := range schema.Fields {
		if !identifierPattern.MatchString(name) || reservedFieldName(name) {
			return fmt.Errorf("invalid or reserved field name %q", boundedName(name))
		}
		for _, raw := range []json.RawMessage{field.Default, field.Minimum, field.Maximum} {
			if len(raw) > MaxSchemaBytes-schemaValueBytes {
				return fmt.Errorf("schema exceeds %d bytes", MaxSchemaBytes)
			}
			schemaValueBytes += len(raw)
		}
		// Even one byte per enum item would exceed the limit at this count.
		if len(field.Enum) > MaxSchemaBytes-schemaValueBytes {
			return fmt.Errorf("schema exceeds %d bytes", MaxSchemaBytes)
		}
		for _, raw := range field.Enum {
			if len(raw) > MaxSchemaBytes-schemaValueBytes {
				return fmt.Errorf("schema exceeds %d bytes", MaxSchemaBytes)
			}
			schemaValueBytes += len(raw)
		}
		if err := validateField(field); err != nil {
			return fmt.Errorf("field %q: %w", name, err)
		}
	}

	indexNames := make(map[string]bool, len(schema.Indexes))
	for _, index := range schema.Indexes {
		if !identifierPattern.MatchString(index.Name) || indexNames[index.Name] {
			return fmt.Errorf("invalid or duplicate index name %q", boundedName(index.Name))
		}
		indexNames[index.Name] = true
		if len(index.Fields) == 0 || len(index.Fields) > len(schema.Fields) {
			return fmt.Errorf("index %q must name one or more distinct schema fields", index.Name)
		}
		indexed := make(map[string]bool, len(index.Fields))
		for _, name := range index.Fields {
			if _, exists := schema.Fields[name]; !exists || indexed[name] {
				return fmt.Errorf("invalid or duplicate field %q in index %q", boundedName(name), index.Name)
			}
			indexed[name] = true
		}
	}
	return nil
}

func reservedFieldName(name string) bool {
	switch strings.ToLower(name) {
	case "id", "project_id", "collection_id", "version", "schema_version", "created_at", "updated_at", "data":
		return true
	default:
		return false
	}
}

func boundedName(name string) string {
	if len(name) > maxIdentifierBytes {
		return name[:maxIdentifierBytes] + "..."
	}
	return name
}

func canonicalUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	id, err := uuid.Parse(value)
	return err == nil && id.String() == value
}

func validateField(field Field) error {
	switch field.Type {
	case FieldTypeString, FieldTypeInteger, FieldTypeDecimal, FieldTypeBoolean, FieldTypeTimestamp, FieldTypeUUID, FieldTypeJSON, FieldTypeReference:
	default:
		return errors.New("unsupported field type")
	}
	if field.Type == FieldTypeDecimal {
		if field.Precision < 1 || field.Precision > maxDecimalPrecision || field.Scale < 0 || field.Scale > field.Precision {
			return fmt.Errorf("decimal requires precision from 1 to %d and scale from 0 to precision", maxDecimalPrecision)
		}
	} else if field.Precision != 0 || field.Scale != 0 {
		return errors.New("precision and scale require a decimal field")
	}
	if field.Type == FieldTypeReference {
		if !canonicalUUID(field.ReferenceCollection) {
			return errors.New("reference_collection must be a canonical collection UUID")
		}
	} else if field.ReferenceCollection != "" {
		return errors.New("reference_collection requires a reference field")
	}

	if field.MinLength != nil || field.MaxLength != nil {
		if field.Type != FieldTypeString {
			return errors.New("length constraints require a string field")
		}
		if (field.MinLength != nil && *field.MinLength < 0) || (field.MaxLength != nil && *field.MaxLength < 0) ||
			(field.MinLength != nil && field.MaxLength != nil && *field.MinLength > *field.MaxLength) {
			return errors.New("invalid string length bounds")
		}
	}
	if field.Minimum != nil || field.Maximum != nil {
		if field.Type != FieldTypeInteger && field.Type != FieldTypeDecimal {
			return errors.New("numeric bounds require an integer or decimal field")
		}
		minimum, maximum, err := numericBounds(field)
		if err != nil {
			return err
		}
		if minimum != nil && maximum != nil && minimum.Cmp(maximum) > 0 {
			return errors.New("minimum exceeds maximum")
		}
	}
	withoutEnum := field
	withoutEnum.Enum = nil
	for _, option := range field.Enum {
		if _, err := validateFieldValue(withoutEnum, option); err != nil {
			return fmt.Errorf("invalid enum value: %w", err)
		}
	}
	if field.Default != nil {
		if _, err := validateFieldValue(field, field.Default); err != nil {
			return fmt.Errorf("invalid default: %w", err)
		}
	}
	return nil
}

type fieldValue struct {
	raw    json.RawMessage
	number *big.Rat
	text   string
}

func validateFieldValue(field Field, raw json.RawMessage) (fieldValue, error) {
	value, err := parseFieldValue(field, raw)
	if err != nil {
		return fieldValue{}, err
	}
	if bytes.Equal(value.raw, []byte("null")) {
		return value, nil
	}
	if field.Minimum != nil || field.Maximum != nil {
		minimum, maximum, err := numericBounds(field)
		if err != nil {
			return fieldValue{}, err
		}
		if (minimum != nil && value.number.Cmp(minimum) < 0) || (maximum != nil && value.number.Cmp(maximum) > 0) {
			return fieldValue{}, errors.New("value is outside the numeric bounds")
		}
	}
	if len(field.Enum) == 0 {
		return value, nil
	}
	candidate, err := comparableEnumValue(field.Type, value)
	if err != nil {
		return fieldValue{}, err
	}
	for _, option := range field.Enum {
		allowed, err := parseFieldValue(field, option)
		if err != nil {
			return fieldValue{}, err
		}
		comparable, err := comparableEnumValue(field.Type, allowed)
		if err != nil {
			return fieldValue{}, err
		}
		if reflect.DeepEqual(candidate, comparable) {
			return value, nil
		}
	}
	return fieldValue{}, errors.New("value is not in the enum")
}

func numericBounds(field Field) (minimum, maximum *big.Rat, err error) {
	for _, bound := range []struct {
		name   string
		raw    json.RawMessage
		target **big.Rat
	}{{"minimum", field.Minimum, &minimum}, {"maximum", field.Maximum, &maximum}} {
		if bound.raw == nil {
			continue
		}
		value, err := parseFieldValue(field, bound.raw)
		if err != nil || value.number == nil {
			return nil, nil, fmt.Errorf("%s must be a valid numeric value of the field type", bound.name)
		}
		*bound.target = value.number
	}
	return minimum, maximum, nil
}

func parseFieldValue(field Field, raw json.RawMessage) (fieldValue, error) {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return fieldValue{}, errors.New("expected a valid JSON value")
	}
	raw = bytes.TrimSpace(raw)
	value := fieldValue{raw: raw}
	if bytes.Equal(raw, []byte("null")) {
		if !field.Nullable {
			return fieldValue{}, errors.New("value must not be null")
		}
		return value, nil
	}

	switch field.Type {
	case FieldTypeString, FieldTypeTimestamp, FieldTypeUUID, FieldTypeReference:
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return fieldValue{}, errors.New("expected a JSON string")
		}
		switch field.Type {
		case FieldTypeString:
			length := utf8.RuneCountInString(text)
			if (field.MinLength != nil && length < *field.MinLength) || (field.MaxLength != nil && length > *field.MaxLength) {
				return fieldValue{}, errors.New("value is outside the string length bounds")
			}
			// Preserve the input spelling for ordinary strings. Enums compare
			// decoded values so equivalent escapes match.
			value.text = text
		case FieldTypeTimestamp:
			instant, err := time.Parse(time.RFC3339Nano, text)
			if err != nil || !timestampPattern.MatchString(text) {
				return fieldValue{}, errors.New("expected an RFC3339 timestamp")
			}
			instant = instant.UTC()
			if instant.Year() < 0 || instant.Year() > 9999 {
				return fieldValue{}, errors.New("timestamp is outside the supported UTC range")
			}
			value.raw = json.RawMessage(strconv.Quote(instant.Format(time.RFC3339Nano)))
		case FieldTypeUUID, FieldTypeReference:
			if !canonicalUUID(text) {
				return fieldValue{}, errors.New("expected a canonical UUID")
			}
			value.raw = json.RawMessage(strconv.Quote(text))
		}
	case FieldTypeInteger:
		number, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			return fieldValue{}, errors.New("expected a signed 64-bit JSON integer")
		}
		value.number = new(big.Rat).SetInt64(number)
	case FieldTypeDecimal:
		text := string(raw)
		if !decimalPattern.MatchString(text) {
			return fieldValue{}, errors.New("expected a fixed-point JSON number")
		}
		integral, fractional, _ := strings.Cut(strings.TrimPrefix(text, "-"), ".")
		integralDigits := len(strings.TrimLeft(integral, "0"))
		if len(fractional) > field.Scale || integralDigits > field.Precision-field.Scale {
			return fieldValue{}, errors.New("decimal exceeds the field precision or scale")
		}
		value.number, _ = new(big.Rat).SetString(text)
	case FieldTypeBoolean:
		if !bytes.Equal(raw, []byte("true")) && !bytes.Equal(raw, []byte("false")) {
			return fieldValue{}, errors.New("expected a JSON boolean")
		}
	case FieldTypeJSON:
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return fieldValue{}, err
		}
		value.raw = compact.Bytes()
	default:
		return fieldValue{}, errors.New("unsupported field type")
	}
	return value, nil
}

func comparableEnumValue(kind FieldType, value fieldValue) (any, error) {
	if bytes.Equal(value.raw, []byte("null")) {
		return nil, nil
	}
	switch kind {
	case FieldTypeString:
		return value.text, nil
	case FieldTypeInteger, FieldTypeDecimal:
		return value.number.RatString(), nil
	case FieldTypeJSON:
		decoder := json.NewDecoder(bytes.NewReader(value.raw))
		decoder.UseNumber()
		var decoded any
		err := decoder.Decode(&decoded)
		return decoded, err
	default:
		return string(value.raw), nil
	}
}
