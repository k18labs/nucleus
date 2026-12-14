package nucleus

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

const maxSecretValueBytes = 1 << 20

func (c *Client) ListSecrets(ctx context.Context, accessToken string, limit int, cursor string) (SecretPage, error) {
	query, err := storagePageQuery(limit, cursor)
	if err != nil {
		return SecretPage{}, err
	}
	var page SecretPage
	err = c.do(ctx, http.MethodGet, "/secrets"+query, accessToken, nil, &page)
	return page, err
}

// Secrets iterates secret metadata page by page. Secret values are never
// returned by this iterator.
func (c *Client) Secrets(ctx context.Context, accessToken string, limit int) *PageIterator[SecretMetadata] {
	return cursorPageIterator(ctx, func(ctx context.Context, cursor string) ([]SecretMetadata, *string, error) {
		page, err := c.ListSecrets(ctx, accessToken, limit, cursor)
		return page.Items, page.NextCursor, err
	})
}

func (c *Client) CreateSecret(ctx context.Context, accessToken, name, value string, proof StepUpProof) (SecretMetadata, error) {
	if !validSecretName(name) {
		return SecretMetadata{}, errors.New("nucleus: invalid secret name")
	}
	if err := validateSecretValue(value); err != nil {
		return SecretMetadata{}, err
	}
	if err := validateStepUpProof(proof); err != nil {
		return SecretMetadata{}, err
	}
	if err := c.StepUp(ctx, accessToken, proof); err != nil {
		return SecretMetadata{}, err
	}
	var metadata SecretMetadata
	err := c.do(ctx, http.MethodPost, "/secrets", accessToken, struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}{name, value}, &metadata)
	return metadata, err
}

func (c *Client) CreateSecretVersion(ctx context.Context, accessToken, secretID, value string, proof StepUpProof) (SecretMetadata, error) {
	if err := validateSegment(secretID, "secret ID"); err != nil {
		return SecretMetadata{}, err
	}
	if err := validateSecretValue(value); err != nil {
		return SecretMetadata{}, err
	}
	if err := validateStepUpProof(proof); err != nil {
		return SecretMetadata{}, err
	}
	if err := c.StepUp(ctx, accessToken, proof); err != nil {
		return SecretMetadata{}, err
	}
	var metadata SecretMetadata
	err := c.do(ctx, http.MethodPut, "/secrets/"+url.PathEscape(secretID)+"/versions", accessToken, struct {
		Value string `json:"value"`
	}{value}, &metadata)
	return metadata, err
}

func (c *Client) RevokeSecret(ctx context.Context, accessToken, secretID string, proof StepUpProof) error {
	if err := validateSegment(secretID, "secret ID"); err != nil {
		return err
	}
	if err := validateStepUpProof(proof); err != nil {
		return err
	}
	if err := c.StepUp(ctx, accessToken, proof); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, "/secrets/"+url.PathEscape(secretID), accessToken, nil, nil)
}

func validateSecretValue(value string) error {
	if len(value) > maxSecretValueBytes {
		return errors.New("nucleus: secret value exceeds 1048576 bytes")
	}
	return nil
}

func validSecretName(name string) bool {
	if len(name) < 1 || len(name) > 128 || !((name[0] >= 'A' && name[0] <= 'Z') || (name[0] >= 'a' && name[0] <= 'z')) {
		return false
	}
	for _, r := range name[1:] {
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
