// Package policy evaluates bounded, typed project authorization policies.
// It does not execute SQL or interpret user supplied code.
package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/scalar"
)

const (
	MaxDepth       = 8
	MaxNodes       = 64
	MaxPolicyBytes = 16 * 1024
	MaxRules       = 256
	MaxFields      = 256
	MaxAttributes  = 32
	maxSetValues   = 32
	maxTextBytes   = 1024
	maxFieldBytes  = 256
)

// ErrMissingValue identifies a declared operand with no value on this record.
var ErrMissingValue = errors.New("missing policy operand")

type Kind string

const (
	KindString  Kind = "string"
	KindInteger Kind = "integer"
	KindBoolean Kind = "boolean"
	// KindTimestamp is schema-bound. Its wire literals use KindString.
	KindTimestamp Kind = "timestamp"
)

// Value is a tagged scalar. Exactly the field named by Kind must be present.
type Value struct {
	instant *time.Time
	Kind    Kind    `json:"kind"`
	String  *string `json:"string,omitempty"`
	Integer *int64  `json:"integer,omitempty"`
	Boolean *bool   `json:"boolean,omitempty"`
}

func Timestamp(value time.Time) Value { return Value{Kind: KindTimestamp, instant: &value} }

func String(value string) Value { return Value{Kind: KindString, String: &value} }
func Integer(value int64) Value { return Value{Kind: KindInteger, Integer: &value} }
func Boolean(value bool) Value  { return Value{Kind: KindBoolean, Boolean: &value} }

type Op string

const (
	OpAnd                Op = "and"
	OpOr                 Op = "or"
	OpNot                Op = "not"
	OpTrue               Op = "true"
	OpFalse              Op = "false"
	OpEqual              Op = "eq"
	OpNotEqual           Op = "neq"
	OpIn                 Op = "in"
	OpGreaterThan        Op = "gt"
	OpGreaterThanOrEqual Op = "gte"
	OpLessThan           Op = "lt"
	OpLessThanOrEqual    Op = "lte"
)

// Expression is a JSON-compatible expression tree. Comparisons use Field and
// exactly one of Value or CompareField. Membership uses Values.
type Expression struct {
	Op           Op           `json:"op"`
	Field        string       `json:"field,omitempty"`
	Value        *Value       `json:"value,omitempty"`
	CompareField string       `json:"compare_field,omitempty"`
	Values       []Value      `json:"values,omitempty"`
	Children     []Expression `json:"children,omitempty"`
}

type Effect string

const (
	EffectAllow Effect = "allow"
	EffectDeny  Effect = "deny"
)

type Rule struct {
	CollectionID string // empty matches every collection in the project
	ProjectID    string
	ResourceType string
	ResourceID   string // empty matches any resource of ResourceType
	Action       string
	Effect       Effect
	Condition    Expression
}

type Request struct {
	CollectionID string
	Scope        identity.ProjectScope
	ResourceType string
	ResourceID   string
	Action       string
	// Wildcard selects the baseline decision for a create or collection listing.
	Wildcard      bool
	AllowedFields map[string]Kind
	Values        map[string]Value
	// PrincipalAttributes must contain only validated, approved identity
	// attributes loaded by the trusted authentication layer.
	PrincipalAttributes map[string]Value
}

// Decode parses a stored policy expression and validates its shape and field
// types before any request can evaluate it.
func Decode(data []byte, allowedFields map[string]Kind) (Expression, error) {
	return decode(data, fieldSet{declared: allowedFields})
}

// DecodeUnbound checks the bounded wire representation before a collection
// schema is available. Callers must validate field types against that schema.
func DecodeUnbound(data []byte) (Expression, error) {
	return decode(data, fieldSet{unbound: true})
}

// Applicable stored rules are loaded before a collection schema is known. Their shape and literals are checked on load. Authorize
// then binds field names and types to the trusted request schema.
func decode(data []byte, fields fieldSet) (Expression, error) {
	if len(data) == 0 || len(data) > MaxPolicyBytes {
		return Expression{}, fmt.Errorf("policy JSON must be between 1 and %d bytes", MaxPolicyBytes)
	}
	if !utf8.Valid(data) {
		return Expression{}, fmt.Errorf("policy JSON must be UTF-8")
	}
	// encoding/json otherwise accepts repeated keys and case-insensitive
	// struct fields, allowing ambiguous stored authorization decisions.
	shape := json.NewDecoder(bytes.NewReader(data))
	shape.UseNumber()
	if err := checkJSONValue(shape, "expression", 0); err != nil {
		return Expression{}, fmt.Errorf("decode policy: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var expression Expression
	if err := decoder.Decode(&expression); err != nil {
		return Expression{}, fmt.Errorf("decode policy: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Expression{}, fmt.Errorf("decode policy: multiple JSON values")
		}
		return Expression{}, fmt.Errorf("decode policy trailing data: %w", err)
	}
	if err := fields.validate(expression); err != nil {
		return Expression{}, err
	}
	return expression, nil
}

func checkJSONValue(dec *json.Decoder, property string, depth int) error {
	// A child expression contributes one array and one object. Scalar
	// membership lists can add two more containers at the deepest node.
	if depth > 2*MaxDepth+2 {
		return fmt.Errorf("policy JSON nesting exceeds limit")
	}
	token, err := dec.Token()
	if err != nil {
		return err
	}
	// Verify the wire type while presence is still visible. encoding/json
	// otherwise treats a null operand as an omitted field.
	switch property {
	case "expression", "value":
		if token == json.Delim('{') {
			seen := make(map[string]bool)
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || seen[name] || name == "expression" {
					return fmt.Errorf("invalid or repeated policy property")
				}
				seen[name] = true
				if err := checkJSONValue(dec, name, depth+1); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		}
	case "values", "children":
		if token == json.Delim('[') && dec.More() {
			element := "value"
			if property == "children" {
				element = "expression"
			}
			for dec.More() {
				if err := checkJSONValue(dec, element, depth+1); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		}
	case "op", "kind", "field", "compare_field":
		if v, ok := token.(string); ok && v != "" {
			return nil
		}
	case "string":
		if _, ok := token.(string); ok {
			return nil
		}
	case "boolean":
		if _, ok := token.(bool); ok {
			return nil
		}
	case "integer":
		if _, ok := token.(json.Number); ok {
			return nil
		}
	default:
		return fmt.Errorf("unknown policy property %q", property)
	}
	return fmt.Errorf("invalid JSON value for policy property %q", property)
}

// Validate rejects unsupported fields, operators, types, and oversized trees.
func Validate(expression Expression, allowedFields map[string]Kind) error {
	return (fieldSet{declared: allowedFields}).validate(expression)
}

type fieldSet struct {
	declared map[string]Kind
	unbound  bool
}

func (fields fieldSet) validate(expression Expression) error {
	nodes := 0
	return fields.validateNode(expression, 1, &nodes)
}

func (fields fieldSet) validateNode(expression Expression, depth int, nodes *int) error {
	*nodes++
	if depth > MaxDepth {
		return fmt.Errorf("policy expression exceeds maximum depth %d", MaxDepth)
	}
	if *nodes > MaxNodes {
		return fmt.Errorf("policy expression exceeds maximum node count %d", MaxNodes)
	}
	switch expression.Op {
	case OpTrue, OpFalse:
		if expression.Field != "" || expression.Value != nil || expression.CompareField != "" || len(expression.Values) != 0 || len(expression.Children) != 0 {
			return fmt.Errorf("policy %q does not accept operands", expression.Op)
		}
		return nil
	case OpAnd, OpOr:
		if expression.Field != "" || expression.Value != nil || expression.CompareField != "" || len(expression.Values) != 0 || len(expression.Children) == 0 {
			return fmt.Errorf("policy %q requires child expressions only", expression.Op)
		}
		for _, child := range expression.Children {
			if err := fields.validateNode(child, depth+1, nodes); err != nil {
				return err
			}
		}
		return nil
	case OpNot:
		if expression.Field != "" || expression.Value != nil || expression.CompareField != "" || len(expression.Values) != 0 || len(expression.Children) != 1 {
			return fmt.Errorf("policy not requires exactly one child expression")
		}
		return fields.validateNode(expression.Children[0], depth+1, nodes)
	case OpEqual, OpNotEqual, OpGreaterThan, OpGreaterThanOrEqual, OpLessThan, OpLessThanOrEqual:
		if len(expression.Children) != 0 || len(expression.Values) != 0 {
			return fmt.Errorf("policy %q accepts only a field comparison", expression.Op)
		}
		fieldKind, err := fields.kind(expression.Field)
		if err != nil {
			return err
		}
		if (expression.Value == nil) == (expression.CompareField == "") {
			return fmt.Errorf("policy %q requires exactly one right-hand operand", expression.Op)
		}
		rightKind := fieldKind
		if expression.Value != nil {
			bound, err := bindLiteral(*expression.Value, fieldKind)
			if err != nil {
				return err
			}
			rightKind = bound.Kind
		} else {
			rightKind, err = fields.kind(expression.CompareField)
			if err != nil {
				return err
			}
		}
		if fieldKind != "" && rightKind != "" && fieldKind != rightKind {
			return fmt.Errorf("policy comparison has mismatched operand types %q and %q", fieldKind, rightKind)
		}
		if isOrdered(expression.Op) && (fieldKind == KindBoolean || rightKind == KindBoolean) {
			return fmt.Errorf("policy ordered comparison does not support boolean fields")
		}
		return nil
	case OpIn:
		if expression.Field == "" || expression.Value != nil || expression.CompareField != "" || len(expression.Children) != 0 || len(expression.Values) == 0 || len(expression.Values) > maxSetValues {
			return fmt.Errorf("policy in requires a field and between 1 and %d values", maxSetValues)
		}
		kind, err := fields.kind(expression.Field)
		if err != nil {
			return err
		}
		if kind == "" {
			kind = expression.Values[0].Kind
		}
		for _, value := range expression.Values {
			bound, err := bindLiteral(value, kind)
			if err != nil {
				return err
			}
			if bound.Kind != kind {
				return fmt.Errorf("policy membership value type %q does not match field type %q", value.Kind, kind)
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported policy operator %q", expression.Op)
	}
}

func (fields fieldSet) kind(name string) (Kind, error) {
	if name == "" || len(name) > maxFieldBytes || strings.TrimSpace(name) != name {
		return "", fmt.Errorf("policy field name must be non-empty, unpadded, and at most %d bytes", maxFieldBytes)
	}
	if !strings.HasPrefix(name, "record.") && !strings.HasPrefix(name, "principal.") {
		return "", fmt.Errorf("policy field %q is outside the record and principal namespaces", name)
	}
	if fields.unbound {
		switch name {
		case "principal.id", "principal.type", "principal.project_id", "record.project_id":
			return KindString, nil
		}
		if suffix, ok := strings.CutPrefix(name, "record."); ok && suffix != "" {
			return "", nil
		}
		if suffix, ok := strings.CutPrefix(name, "principal.attributes."); ok && validAttributeName(suffix) {
			return "", nil
		}
		return "", fmt.Errorf("unsupported policy field %q", name)
	}
	kind, ok := fields.declared[name]
	if !ok {
		return "", fmt.Errorf("policy field %q is not allowed", name)
	}
	if !validKind(kind) {
		return "", fmt.Errorf("policy field %q has unsupported type %q", name, kind)
	}
	return kind, nil
}

// bindLiteral enforces the wire budget and resolves the collection field's scalar type.
func bindLiteral(value Value, kind Kind) (Value, error) {
	if err := validateScalar(value); err != nil {
		return Value{}, err
	}
	if value.Kind == KindTimestamp || value.String != nil && len(*value.String) > maxTextBytes {
		return Value{}, fmt.Errorf("invalid policy literal for type %q", value.Kind)
	}
	if kind == KindTimestamp && value.Kind == KindString {
		instant, err := scalar.ParseTimestamp(*value.String)
		if err != nil {
			return Value{}, err
		}
		return Timestamp(instant), nil
	}
	return value, nil
}

func validateScalar(value Value) error {
	valid := false
	switch value.Kind {
	case KindString:
		valid = value.String != nil && value.Integer == nil && value.Boolean == nil && utf8.ValidString(*value.String)
	case KindTimestamp:
		valid = value.instant != nil && value.String == nil && value.Integer == nil && value.Boolean == nil
	case KindInteger:
		valid = value.String == nil && value.Integer != nil && value.Boolean == nil
	case KindBoolean:
		valid = value.String == nil && value.Integer == nil && value.Boolean != nil
	}
	if !valid {
		return fmt.Errorf("invalid policy value for type %q", value.Kind)
	}
	return nil
}

func validKind(kind Kind) bool {
	return kind == KindTimestamp || kind == KindString || kind == KindInteger || kind == KindBoolean
}

func isOrdered(op Op) bool {
	return op == OpGreaterThan || op == OpGreaterThanOrEqual || op == OpLessThan || op == OpLessThanOrEqual
}

// Evaluate validates and evaluates one expression. Missing fields, malformed
// values, or type mismatches return an error so callers can fail closed.
func Evaluate(expression Expression, allowedFields map[string]Kind, values map[string]Value) (bool, error) {
	if len(allowedFields) > MaxFields || len(values) > MaxFields {
		return false, fmt.Errorf("policy evaluation exceeds the %d-field limit", MaxFields)
	}
	if err := Validate(expression, allowedFields); err != nil {
		return false, err
	}
	for field, value := range values {
		kind, ok := allowedFields[field]
		if !ok {
			return false, fmt.Errorf("policy value field %q is not allowed", field)
		}
		if err := validateScalar(value); err != nil || value.Kind != kind {
			return false, fmt.Errorf("policy value for field %q does not match its validated type", field)
		}
	}
	return evaluateNode(expression, values)
}

func evaluateNode(expression Expression, values map[string]Value) (bool, error) {
	switch expression.Op {
	case OpTrue:
		return true, nil
	case OpFalse:
		return false, nil
	case OpAnd:
		for _, child := range expression.Children {
			match, err := evaluateNode(child, values)
			if err != nil || !match {
				return false, err
			}
		}
		return true, nil
	case OpOr:
		for _, child := range expression.Children {
			match, err := evaluateNode(child, values)
			if err != nil {
				return false, err
			}
			if match {
				return true, nil
			}
		}
		return false, nil
	case OpNot:
		match, err := evaluateNode(expression.Children[0], values)
		return !match, err
	case OpIn:
		actual, err := valueAt(expression.Field, values)
		if err != nil {
			return false, err
		}
		for _, candidate := range expression.Values {
			bound, err := bindLiteral(candidate, actual.Kind)
			if err != nil {
				return false, err
			}
			if equal(actual, bound) {
				return true, nil
			}
		}
		return false, nil
	default:
		left, err := valueAt(expression.Field, values)
		if err != nil {
			return false, err
		}
		var right Value
		if expression.Value != nil {
			right, err = bindLiteral(*expression.Value, left.Kind)
			if err != nil {
				return false, err
			}
		} else {
			right, err = valueAt(expression.CompareField, values)
			if err != nil {
				return false, err
			}
		}
		return compare(expression.Op, left, right)
	}
}

func valueAt(name string, values map[string]Value) (Value, error) {
	value, ok := values[name]
	if !ok {
		return Value{}, fmt.Errorf("%w: %s", ErrMissingValue, name)
	}
	return value, nil
}

func equal(left, right Value) bool {
	if left.Kind != right.Kind {
		return false
	}
	switch left.Kind {
	case KindTimestamp:
		return left.instant.Equal(*right.instant)
	case KindString:
		return *left.String == *right.String
	case KindInteger:
		return *left.Integer == *right.Integer
	case KindBoolean:
		return *left.Boolean == *right.Boolean
	default:
		return false
	}
}

func compare(op Op, left, right Value) (bool, error) {
	if left.Kind != right.Kind {
		return false, fmt.Errorf("policy evaluated operand type mismatch %q and %q", left.Kind, right.Kind)
	}
	if op == OpEqual {
		return equal(left, right), nil
	}
	if op == OpNotEqual {
		return !equal(left, right), nil
	}
	var order int
	switch left.Kind {
	case KindTimestamp:
		order = left.instant.Compare(*right.instant)
	case KindInteger:
		switch {
		case *left.Integer < *right.Integer:
			order = -1
		case *left.Integer > *right.Integer:
			order = 1
		}
	case KindString:
		switch {
		case *left.String < *right.String:
			order = -1
		case *left.String > *right.String:
			order = 1
		}
	default:
		return false, fmt.Errorf("policy ordered comparison does not support type %q", left.Kind)
	}
	switch op {
	case OpGreaterThan:
		return order > 0, nil
	case OpGreaterThanOrEqual:
		return order >= 0, nil
	case OpLessThan:
		return order < 0, nil
	case OpLessThanOrEqual:
		return order <= 0, nil
	default:
		return false, fmt.Errorf("unsupported policy comparison %q", op)
	}
}

// Authorize combines an already-resolved project role with the project's
// record rules. A role permission is necessary but never sufficient; a
// matching policy allow is also required. Rules from another project are
// ignored, deny rules override allows, and no matching allow means denial.
func Authorize(request Request, rules []Rule) (bool, error) {
	if !request.Scope.Valid() {
		return false, fmt.Errorf("authorization requires a valid project scope")
	}
	if request.ResourceType == "" || request.Action == "" {
		return false, fmt.Errorf("authorization resource and action must not be empty")
	}
	if request.Wildcard {
		canUseBaseline := (request.ResourceType == "bucket" && (request.Action == "bucket.create" || request.Action == "bucket.read")) ||
			(request.ResourceType == "collection" && (request.Action == "collection.create" || request.Action == "collection.read")) ||
			(request.ResourceType == "record" && request.Action == "record.write")
		if request.ResourceID != "" || !canUseBaseline {
			return false, fmt.Errorf("invalid wildcard authorization request")
		}
	} else if request.ResourceID == "" {
		return false, fmt.Errorf("authorization requires a concrete resource ID")
	}
	if !request.Scope.HasPermission(request.Action) {
		return false, nil
	}
	if len(rules) > MaxRules {
		return false, fmt.Errorf("authorization input exceeds configured policy bounds")
	}
	allowedFields, values, err := request.operands()
	if err != nil {
		return false, err
	}

	var allowed, denied bool
	var missing error
	for _, rule := range rules {
		if rule.ProjectID != request.Scope.ProjectID() || (rule.CollectionID != "" && rule.CollectionID != request.CollectionID) || rule.ResourceType != request.ResourceType || rule.Action != request.Action || (rule.ResourceID != "" && rule.ResourceID != request.ResourceID) {
			continue
		}
		if rule.Effect != EffectAllow && rule.Effect != EffectDeny {
			return false, fmt.Errorf("unsupported policy effect %q", rule.Effect)
		}
		matches, err := Evaluate(rule.Condition, allowedFields, values)
		if errors.Is(err, ErrMissingValue) {
			// Deny this candidate, but still validate every other matching
			// rule so malformed persisted policy fails the entire request.
			missing = err
			continue
		}
		if err != nil {
			return false, err
		}
		if matches && rule.Effect == EffectDeny {
			denied = true
		}
		if matches && rule.Effect == EffectAllow {
			allowed = true
		}
	}
	return allowed && !denied && missing == nil, missing
}

// WithProjectFields adds the built-in fields bound by the trusted project scope.
func WithProjectFields(recordFields map[string]Kind) map[string]Kind {
	allowedFields := make(map[string]Kind, len(recordFields)+4)
	for name, kind := range recordFields {
		allowedFields[name] = kind
	}
	for _, name := range [...]string{"principal.id", "principal.type", "principal.project_id", "record.project_id"} {
		allowedFields[name] = KindString
	}
	return allowedFields
}

// EvaluateCondition evaluates one condition using the same identity bindings as Authorize.
func (request Request) EvaluateCondition(expression Expression) (bool, error) {
	fields, values, err := request.operands()
	if err != nil {
		return false, err
	}
	return Evaluate(expression, fields, values)
}

func (request Request) operands() (map[string]Kind, map[string]Value, error) {
	if !request.Scope.Valid() || len(request.AllowedFields) > MaxFields || len(request.Values) > MaxFields || len(request.PrincipalAttributes) > MaxAttributes {
		return nil, nil, fmt.Errorf("invalid scope or oversized policy operands")
	}
	allowedFields := WithProjectFields(request.AllowedFields)
	for name := range request.AllowedFields {
		if !strings.HasPrefix(name, "record.") {
			return nil, nil, fmt.Errorf("only validated record fields may be supplied by the caller")
		}
	}
	values := make(map[string]Value, len(request.Values)+4)
	for name, value := range request.Values {
		if !strings.HasPrefix(name, "record.") {
			return nil, nil, fmt.Errorf("caller supplied a reserved policy field %q", name)
		}
		values[name] = value
	}
	for name, value := range request.PrincipalAttributes {
		field := "principal.attributes." + name
		if !validAttributeName(name) || len(field) > maxFieldBytes {
			return nil, nil, fmt.Errorf("caller supplied an invalid principal attribute name")
		}
		if _, err := bindLiteral(value, value.Kind); err != nil {
			return nil, nil, fmt.Errorf("caller supplied an invalid principal attribute value")
		}
		allowedFields[field] = value.Kind
		values[field] = value
	}
	principal := request.Scope.Principal()
	values["principal.id"] = String(principal.ID())
	values["principal.type"] = String(string(principal.Type()))
	values["principal.project_id"] = String(request.Scope.ProjectID())
	values["record.project_id"] = String(request.Scope.ProjectID())
	return allowedFields, values, nil
}

func validAttributeName(name string) bool {
	if len(name) == 0 || len(name) > 128 || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := 1; i < len(name); i++ {
		ch := name[i]
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' {
			return false
		}
	}
	return true
}
