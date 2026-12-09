package database

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/policy"
)

// PolicyFields includes exactly the scalar record fields and trusted identity
// fields available when this collection's record policies are evaluated.
func PolicyFields(schema CollectionSchema) map[string]policy.Kind {
	return policy.WithProjectFields(recordFields(schema))
}

// PreviewRecordCondition evaluates only supplied sample data. Missing optional
// operands fail closed, as they do on a real record operation.
func PreviewRecordCondition(scope identity.ProjectScope, schema CollectionSchema, expression policy.Expression, sample map[string]json.RawMessage) (bool, error) {
	data, err := NormalizeRecordData(schema, sample)
	if err != nil {
		return false, err
	}
	fields := recordFields(schema)
	values := make(map[string]policy.Value)
	if err := collectValues(expression, fields, data, values); err != nil {
		return false, fmt.Errorf("%w: invalid sample value: %v", ErrInvalid, err)
	}
	request := policy.Request{Scope: scope, AllowedFields: fields, Values: values}
	ok, err := request.EvaluateCondition(expression)
	if errors.Is(err, policy.ErrMissingValue) {
		return false, nil
	}
	return ok, err
}
