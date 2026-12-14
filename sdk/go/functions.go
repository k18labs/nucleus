package nucleus

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

const maxFunctionArtifactBytes = 700 << 10
const maxFunctionManifestBytes = 8192

// StepUpProof supplies the account password and, for an operator principal,
// the active MFA code required by the server's recent-verification check.
type StepUpProof struct {
	Password string
	Code     string
}

func functionPageQuery(limit int, cursor string) (string, error) {
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 200 {
		return "", errors.New("nucleus: function page limit must be between 1 and 200")
	}
	query := url.Values{}
	query.Set("limit", fmt.Sprint(limit))
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	return "?" + query.Encode(), nil
}

func (c *Client) ListFunctions(ctx context.Context, accessToken string, limit int, cursor string) (FunctionPage, error) {
	query, err := functionPageQuery(limit, cursor)
	if err != nil {
		return FunctionPage{}, err
	}
	var page FunctionPage
	err = c.do(ctx, http.MethodGet, "/functions"+query, accessToken, nil, &page)
	return page, err
}

// Functions iterates function metadata page by page.
func (c *Client) Functions(ctx context.Context, accessToken string, limit int) *PageIterator[Function] {
	return cursorPageIterator(ctx, func(ctx context.Context, cursor string) ([]Function, *string, error) {
		page, err := c.ListFunctions(ctx, accessToken, limit, cursor)
		return page.Items, page.NextCursor, err
	})
}

func (c *Client) ListFunctionRevisions(ctx context.Context, accessToken, functionID string, limit int) (FunctionRevisionPage, error) {
	if err := validateSegment(functionID, "function ID"); err != nil {
		return FunctionRevisionPage{}, err
	}
	query, err := functionPageQuery(limit, "")
	if err != nil {
		return FunctionRevisionPage{}, err
	}
	var page FunctionRevisionPage
	err = c.do(ctx, http.MethodGet, "/functions/"+url.PathEscape(functionID)+"/revisions"+query, accessToken, nil, &page)
	return page, err
}

func (c *Client) CreateFunction(ctx context.Context, accessToken, name string, artifact []byte, manifest FunctionManifest, proof StepUpProof) (Function, error) {
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return Function{}, errors.New("nucleus: invalid function manifest")
	}
	if err := validateFunctionWrite(name, artifact, manifestJSON, proof); err != nil {
		return Function{}, err
	}
	if err := c.StepUp(ctx, accessToken, proof); err != nil {
		return Function{}, err
	}
	var result Function
	body := struct {
		Name     string          `json:"name"`
		Artifact string          `json:"artifact"`
		Manifest json.RawMessage `json:"manifest"`
	}{name, base64.StdEncoding.EncodeToString(artifact), manifestJSON}
	err = c.do(ctx, http.MethodPost, "/functions", accessToken, body, &result)
	return result, err
}

func (c *Client) AddFunctionRevision(ctx context.Context, accessToken, functionID string, artifact []byte, manifest FunctionManifest, proof StepUpProof) (FunctionRevision, error) {
	if err := validateSegment(functionID, "function ID"); err != nil {
		return FunctionRevision{}, err
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return FunctionRevision{}, errors.New("nucleus: invalid function manifest")
	}
	if err := validateFunctionWrite("function", artifact, manifestJSON, proof); err != nil {
		return FunctionRevision{}, err
	}
	if err := c.StepUp(ctx, accessToken, proof); err != nil {
		return FunctionRevision{}, err
	}
	var result FunctionRevision
	body := struct {
		Artifact string          `json:"artifact"`
		Manifest json.RawMessage `json:"manifest"`
	}{base64.StdEncoding.EncodeToString(artifact), manifestJSON}
	err = c.do(ctx, http.MethodPost, "/functions/"+url.PathEscape(functionID)+"/revisions", accessToken, body, &result)
	return result, err
}

func (c *Client) SetActiveFunctionRevision(ctx context.Context, accessToken, functionID, revisionID string, proof StepUpProof) (Function, error) {
	if err := validateSegment(functionID, "function ID"); err != nil {
		return Function{}, err
	}
	if err := validateSegment(revisionID, "revision ID"); err != nil {
		return Function{}, err
	}
	if err := validateStepUpProof(proof); err != nil {
		return Function{}, err
	}
	if err := c.StepUp(ctx, accessToken, proof); err != nil {
		return Function{}, err
	}
	var result Function
	err := c.do(ctx, http.MethodPost, "/functions/"+url.PathEscape(functionID)+"/activate", accessToken, struct {
		RevisionID string `json:"revision_id"`
	}{revisionID}, &result)
	return result, err
}

func (c *Client) StepUp(ctx context.Context, accessToken string, proof StepUpProof) error {
	if err := validateStepUpProof(proof); err != nil {
		return err
	}
	body := map[string]string{"password": proof.Password}
	if proof.Code != "" {
		body["code"] = proof.Code
	}
	return c.do(ctx, http.MethodPost, "/auth/step-up", accessToken, body, nil)
}

func validateStepUpProof(proof StepUpProof) error {
	if proof.Password == "" || len(proof.Password) > 1024 || !utf8.ValidString(proof.Password) {
		return errors.New("nucleus: step-up requires a valid password")
	}
	if len(proof.Code) > 64 || strings.ContainsAny(proof.Code, "\r\n") {
		return errors.New("nucleus: invalid step-up code")
	}
	return nil
}

func validateFunctionWrite(name string, artifact []byte, manifestJSON json.RawMessage, proof StepUpProof) error {
	if len(name) < 1 || len(name) > 64 || !((name[0] >= 'A' && name[0] <= 'Z') || (name[0] >= 'a' && name[0] <= 'z')) {
		return errors.New("nucleus: invalid function name")
	}
	for _, r := range name[1:] {
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return errors.New("nucleus: invalid function name")
		}
	}
	if len(artifact) < 8 || len(artifact) > maxFunctionArtifactBytes || !bytes.Equal(artifact[:4], []byte{0, 0x61, 0x73, 0x6d}) || !bytes.Equal(artifact[4:8], []byte{1, 0, 0, 0}) {
		return errors.New("nucleus: function artifact must be at most 716800 bytes")
	}
	if !validManifestJSON(manifestJSON) {
		return errors.New("nucleus: invalid function manifest")
	}
	var manifest FunctionManifest
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		return errors.New("nucleus: invalid function manifest")
	}
	if len(manifest.Entrypoint) < 1 || len(manifest.Entrypoint) > 64 {
		return errors.New("nucleus: invalid function manifest")
	}
	first := manifest.Entrypoint[0]
	if !((first >= 'A' && first <= 'Z') || (first >= 'a' && first <= 'z') || first == '_') {
		return errors.New("nucleus: invalid function manifest entrypoint")
	}
	for _, r := range manifest.Entrypoint[1:] {
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
			return errors.New("nucleus: invalid function manifest entrypoint")
		}
	}
	if err := validateStepUpProof(proof); err != nil {
		return err
	}
	return nil
}

func validManifestJSON(raw []byte) bool {
	if len(raw) == 0 || len(raw) > maxFunctionManifestBytes || duplicateJSON(raw) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var manifest FunctionManifest
	if err := decoder.Decode(&manifest); err != nil || manifest.ABIVersion != 1 || manifest.Entrypoint == "" || manifest.Capabilities == nil || len(manifest.Capabilities) != 0 {
		return false
	}
	return decoder.Decode(new(any)) == io.EOF
}

func duplicateJSON(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var walk func() bool
	walk = func() bool {
		token, err := decoder.Token()
		if err != nil {
			return true
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return false
		}
		switch delim {
		case '{':
			seen := make(map[string]struct{})
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return false
				}
				name, ok := key.(string)
				if !ok {
					return false
				}
				if _, exists := seen[name]; exists {
					return true
				}
				seen[name] = struct{}{}
				if walk() {
					return true
				}
			}
			closeToken, err := decoder.Token()
			return err != nil || closeToken != json.Delim('}')
		case '[':
			for decoder.More() {
				if walk() {
					return true
				}
			}
			closeToken, err := decoder.Token()
			return err != nil || closeToken != json.Delim(']')
		default:
			return true
		}
	}
	if walk() {
		return true
	}
	return decoder.Decode(new(any)) != io.EOF
}
