// Code generated from api/openapi.yaml by sdk/go/generate_contracts.py. DO NOT EDIT.
package nucleus

import "encoding/json"

// Bucket is generated from the Bucket OpenAPI schema.
type Bucket struct {
	ID            string `json:"id"`
	ProjectID     string `json:"project_id"`
	Name          string `json:"name"`
	QuotaBytes    int64  `json:"quota_bytes"`
	PolicyVersion int64  `json:"policy_version"`
	CreatedAt     string `json:"created_at"`
}

// BucketPage is generated from the BucketPage OpenAPI schema.
type BucketPage struct {
	Items      []Bucket `json:"items"`
	NextCursor *string  `json:"next_cursor"`
}

// BucketPolicyRule is generated from the BucketPolicyRule OpenAPI schema.
type BucketPolicyRule struct {
	Action     string          `json:"action"`
	Effect     string          `json:"effect"`
	Expression json.RawMessage `json:"expression"`
}

// BucketPolicySet is generated from the BucketPolicySet OpenAPI schema.
type BucketPolicySet struct {
	Version int64              `json:"version"`
	Rules   []BucketPolicyRule `json:"rules"`
}

// Collection is generated from the Collection OpenAPI schema.
type Collection struct {
	ID            string          `json:"id"`
	ProjectID     string          `json:"project_id"`
	Name          string          `json:"name"`
	Schema        json.RawMessage `json:"schema"`
	SchemaVersion int64           `json:"schema_version"`
	CreatedAt     string          `json:"created_at"`
}

// CollectionPage is generated from the CollectionPage OpenAPI schema.
type CollectionPage struct {
	Items      []Collection `json:"items"`
	NextCursor *string      `json:"next_cursor,omitempty"`
}

// CollectionSchema is generated from the CollectionSchema OpenAPI schema.
type CollectionSchema struct {
	Fields  map[string]Field `json:"fields"`
	Indexes *[]Index         `json:"indexes,omitempty"`
}

// CreateCollectionRequest is generated from the CreateCollection OpenAPI schema.
type CreateCollectionRequest struct {
	Name   string           `json:"name"`
	Schema CollectionSchema `json:"schema"`
}

// CreateFunctionRequest is generated from the CreateFunction OpenAPI schema.
type CreateFunctionRequest struct {
	Name     string           `json:"name"`
	Artifact string           `json:"artifact"`
	Manifest FunctionManifest `json:"manifest"`
}

// CreateFunctionRevisionRequest is generated from the CreateFunctionRevision OpenAPI schema.
type CreateFunctionRevisionRequest struct {
	Artifact string           `json:"artifact"`
	Manifest FunctionManifest `json:"manifest"`
}

// CreateSecretRequest is generated from the CreateSecret OpenAPI schema.
type CreateSecretRequest struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// AuthCredentials is generated from the Credentials OpenAPI schema.
type AuthCredentials struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	AccessExpiresAt  string `json:"access_expires_at"`
	RefreshExpiresAt string `json:"refresh_expires_at"`
	TokenType        string `json:"token_type"`
}

// DownloadURL is generated from the DownloadURL OpenAPI schema.
type DownloadURL struct {
	URL string `json:"url"`
}

// Field is generated from the Field OpenAPI schema.
type Field struct {
	Type                string             `json:"type"`
	Required            *bool              `json:"required,omitempty"`
	Nullable            *bool              `json:"nullable,omitempty"`
	Default             *json.RawMessage   `json:"default,omitempty"`
	Precision           *int64             `json:"precision,omitempty"`
	Scale               *int64             `json:"scale,omitempty"`
	ReferenceCollection *string            `json:"reference_collection,omitempty"`
	MinLength           *int64             `json:"min_length,omitempty"`
	MaxLength           *int64             `json:"max_length,omitempty"`
	Minimum             *json.RawMessage   `json:"minimum,omitempty"`
	Maximum             *json.RawMessage   `json:"maximum,omitempty"`
	Enum                *[]json.RawMessage `json:"enum,omitempty"`
}

// Function is generated from the Function OpenAPI schema.
type Function struct {
	ID               string  `json:"id"`
	ProjectID        string  `json:"project_id"`
	Name             string  `json:"name"`
	ActiveRevisionID *string `json:"active_revision_id,omitempty"`
	CreatedAt        string  `json:"created_at"`
	UpdatedAt        string  `json:"updated_at"`
}

// FunctionManifest is generated from the FunctionManifest OpenAPI schema.
type FunctionManifest struct {
	ABIVersion   int      `json:"abi_version"`
	Entrypoint   string   `json:"entrypoint"`
	Capabilities []string `json:"capabilities"`
}

// FunctionPage is generated from the FunctionPage OpenAPI schema.
type FunctionPage struct {
	Items      []Function `json:"items"`
	NextCursor *string    `json:"next_cursor,omitempty"`
}

// FunctionRevision is generated from the FunctionRevision OpenAPI schema.
type FunctionRevision struct {
	ID             string           `json:"id"`
	FunctionID     string           `json:"function_id"`
	Version        int64            `json:"version"`
	ArtifactDigest string           `json:"artifact_digest"`
	Manifest       FunctionManifest `json:"manifest"`
	CreatedAt      string           `json:"created_at"`
}

// FunctionRevisionPage is generated from the FunctionRevisionPage OpenAPI schema.
type FunctionRevisionPage struct {
	Items []FunctionRevision `json:"items"`
}

// Identity is generated from the Identity OpenAPI schema.
type Identity struct {
	PrincipalID   string   `json:"principal_id"`
	PrincipalType string   `json:"principal_type"`
	ProjectID     string   `json:"project_id"`
	RoleIds       []string `json:"role_ids"`
}

// Index is generated from the Index OpenAPI schema.
type Index struct {
	Name   string   `json:"name"`
	Fields []string `json:"fields"`
	Unique *bool    `json:"unique,omitempty"`
}

// LoginRequest is generated from the Login OpenAPI schema.
type LoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// NewBucketRequest is generated from the NewBucket OpenAPI schema.
type NewBucketRequest struct {
	Name string `json:"name"`
}

// Object is generated from the Object OpenAPI schema.
type Object struct {
	ID          string `json:"id"`
	ProjectID   string `json:"project_id"`
	BucketID    string `json:"bucket_id"`
	ObjectKey   string `json:"object_key"`
	Size        int64  `json:"size"`
	Digest      string `json:"sha256"`
	ContentType string `json:"content_type"`
	CreatedAt   string `json:"created_at"`
}

// ObjectPage is generated from the ObjectPage OpenAPI schema.
type ObjectPage struct {
	Items      []Object `json:"items"`
	NextCursor *string  `json:"next_cursor"`
}

// Record is generated from the Record OpenAPI schema.
type Record struct {
	ID           string                     `json:"id"`
	ProjectID    string                     `json:"project_id"`
	CollectionID string                     `json:"collection_id"`
	Data         map[string]json.RawMessage `json:"data"`
	Version      int64                      `json:"version"`
	CreatedAt    string                     `json:"created_at"`
	UpdatedAt    string                     `json:"updated_at"`
}

// RecordDataRequest is generated from the RecordData OpenAPI schema.
type RecordDataRequest struct {
	Data map[string]json.RawMessage `json:"data"`
}

// RecordPage is generated from the RecordPage OpenAPI schema.
type RecordPage struct {
	Items      []Record `json:"items"`
	NextCursor *string  `json:"next_cursor"`
}

// RefreshRequest is generated from the Refresh OpenAPI schema.
type RefreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// ReplaceBucketPoliciesRequest is generated from the ReplaceBucketPolicies OpenAPI schema.
type ReplaceBucketPoliciesRequest struct {
	ExpectedVersion int64              `json:"expected_version"`
	Rules           []BucketPolicyRule `json:"rules"`
}

// SecretMetadata is generated from the SecretMetadata OpenAPI schema.
type SecretMetadata struct {
	ID            string `json:"id"`
	ProjectID     string `json:"project_id"`
	Name          string `json:"name"`
	ActiveVersion int64  `json:"active_version"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
}

// SecretPage is generated from the SecretPage OpenAPI schema.
type SecretPage struct {
	Items      []SecretMetadata `json:"items"`
	NextCursor *string          `json:"next_cursor"`
}

// SecretValueRequest is generated from the SecretValue OpenAPI schema.
type SecretValueRequest struct {
	Value string `json:"value"`
}

// SetActiveFunctionRevisionRequest is generated from the SetActiveFunctionRevision OpenAPI schema.
type SetActiveFunctionRevisionRequest struct {
	RevisionID string `json:"revision_id"`
}

// OpenAPIOperation describes an operation in the authoritative REST contract.
type OpenAPIOperation struct {
	Method string
	Path   string
}

// openAPIOperations is the generated REST operation catalog.
var openAPIOperations = map[string]OpenAPIOperation{
	"listFunctions":                          {Method: "GET", Path: "/v1/projects/{project_id}/functions"},
	"createFunction":                         {Method: "POST", Path: "/v1/projects/{project_id}/functions"},
	"listFunctionRevisions":                  {Method: "GET", Path: "/v1/projects/{project_id}/functions/{function_id}/revisions"},
	"addFunctionRevision":                    {Method: "POST", Path: "/v1/projects/{project_id}/functions/{function_id}/revisions"},
	"setActiveFunctionRevision":              {Method: "POST", Path: "/v1/projects/{project_id}/functions/{function_id}/activate"},
	"listSecrets":                            {Method: "GET", Path: "/v1/projects/{project_id}/secrets"},
	"createSecret":                           {Method: "POST", Path: "/v1/projects/{project_id}/secrets"},
	"createSecretVersion":                    {Method: "PUT", Path: "/v1/projects/{project_id}/secrets/{secret_id}/versions"},
	"revokeSecret":                           {Method: "DELETE", Path: "/v1/projects/{project_id}/secrets/{secret_id}"},
	"createRealtimeTicket":                   {Method: "POST", Path: "/v1/projects/{project_id}/realtime/tickets"},
	"getLiveness":                            {Method: "GET", Path: "/health/live"},
	"getReadiness":                           {Method: "GET", Path: "/health/ready"},
	"getOperatorMetrics":                     {Method: "GET", Path: "/metrics"},
	"login":                                  {Method: "POST", Path: "/v1/projects/{project_id}/auth/login"},
	"refresh":                                {Method: "POST", Path: "/v1/projects/{project_id}/auth/refresh"},
	"logout":                                 {Method: "POST", Path: "/v1/projects/{project_id}/auth/logout"},
	"getMe":                                  {Method: "GET", Path: "/v1/projects/{project_id}/auth/me"},
	"listCollections":                        {Method: "GET", Path: "/v1/projects/{project_id}/collections"},
	"createCollection":                       {Method: "POST", Path: "/v1/projects/{project_id}/collections"},
	"listRecords":                            {Method: "GET", Path: "/v1/projects/{project_id}/collections/{id}/records"},
	"createRecord":                           {Method: "POST", Path: "/v1/projects/{project_id}/collections/{id}/records"},
	"getRecord":                              {Method: "GET", Path: "/v1/projects/{project_id}/collections/{id}/records/{record_id}"},
	"updateRecord":                           {Method: "PATCH", Path: "/v1/projects/{project_id}/collections/{id}/records/{record_id}"},
	"deleteRecord":                           {Method: "DELETE", Path: "/v1/projects/{project_id}/collections/{id}/records/{record_id}"},
	"listBuckets":                            {Method: "GET", Path: "/v1/projects/{project_id}/buckets"},
	"createBucket":                           {Method: "POST", Path: "/v1/projects/{project_id}/buckets"},
	"uploadObject":                           {Method: "POST", Path: "/v1/projects/{project_id}/buckets/{bucket_id}/uploads"},
	"listObjects":                            {Method: "GET", Path: "/v1/projects/{project_id}/buckets/{bucket_id}/objects"},
	"downloadObject":                         {Method: "GET", Path: "/v1/projects/{project_id}/buckets/{bucket_id}/objects/{object_id}"},
	"deleteObject":                           {Method: "DELETE", Path: "/v1/projects/{project_id}/buckets/{bucket_id}/objects/{object_id}"},
	"createDownloadURL":                      {Method: "POST", Path: "/v1/projects/{project_id}/buckets/{bucket_id}/objects/{object_id}/download-url"},
	"downloadSignedObject":                   {Method: "GET", Path: "/v1/projects/{project_id}/storage/signed/{token}"},
	"listBucketPolicies":                     {Method: "GET", Path: "/v1/projects/{project_id}/buckets/{bucket_id}/policies"},
	"replaceBucketPolicies":                  {Method: "PUT", Path: "/v1/projects/{project_id}/buckets/{bucket_id}/policies"},
	"operatorLogin":                          {Method: "POST", Path: "/v1/auth/operator/login"},
	"operatorRefresh":                        {Method: "POST", Path: "/v1/auth/operator/refresh"},
	"completeOperatorLogin":                  {Method: "POST", Path: "/v1/auth/operator/login/complete"},
	"beginOperatorEnrollment":                {Method: "POST", Path: "/v1/auth/operator/enrollment/begin"},
	"confirmOperatorEnrollment":              {Method: "POST", Path: "/v1/auth/operator/enrollment/confirm"},
	"regenerateOperatorRecoveryCodes":        {Method: "POST", Path: "/v1/auth/operator/recovery-codes/regenerate"},
	"browserOperatorLogin":                   {Method: "POST", Path: "/v1/auth/browser/operator/session"},
	"browserBeginOperatorEnrollment":         {Method: "POST", Path: "/v1/auth/browser/operator/enrollment/begin"},
	"browserCompleteOperatorLogin":           {Method: "POST", Path: "/v1/auth/browser/operator/session/complete"},
	"browserConfirmOperatorEnrollment":       {Method: "POST", Path: "/v1/auth/browser/operator/enrollment/confirm"},
	"regenerateBrowserOperatorRecoveryCodes": {Method: "POST", Path: "/v1/auth/browser/operator/recovery-codes/regenerate"},
	"operatorGetMe":                          {Method: "GET", Path: "/v1/auth/operator/me"},
	"operatorLogout":                         {Method: "POST", Path: "/v1/auth/operator/logout"},
	"operatorStepUp":                         {Method: "POST", Path: "/v1/auth/operator/step-up"},
	"userStepUp":                             {Method: "POST", Path: "/v1/projects/{project_id}/auth/step-up"},
	"getBrowserCSRF":                         {Method: "GET", Path: "/v1/auth/browser/csrf"},
	"browserOperatorRefresh":                 {Method: "POST", Path: "/v1/auth/browser/operator/refresh"},
	"browserOperatorLogout":                  {Method: "POST", Path: "/v1/auth/browser/operator/logout"},
	"browserOperatorStepUp":                  {Method: "POST", Path: "/v1/auth/browser/operator/step-up"},
	"browserUserLogin":                       {Method: "POST", Path: "/v1/projects/{project_id}/auth/browser/session"},
	"browserUserRefresh":                     {Method: "POST", Path: "/v1/projects/{project_id}/auth/browser/session/refresh"},
	"browserUserLogout":                      {Method: "POST", Path: "/v1/projects/{project_id}/auth/browser/session/logout"},
	"browserUserStepUp":                      {Method: "POST", Path: "/v1/projects/{project_id}/auth/browser/session/step-up"},
	"listProjects":                           {Method: "GET", Path: "/v1/projects"},
	"createProject":                          {Method: "POST", Path: "/v1/projects"},
	"adoptStarter":                           {Method: "POST", Path: "/v1/projects/{project_id}/adopt-starter"},
	"listUsers":                              {Method: "GET", Path: "/v1/projects/{project_id}/users"},
	"inviteUser":                             {Method: "POST", Path: "/v1/projects/{project_id}/invitations"},
	"completeInvitation":                     {Method: "POST", Path: "/v1/projects/{project_id}/auth/invitations/complete"},
	"disableUser":                            {Method: "POST", Path: "/v1/projects/{project_id}/users/{user_id}/disable"},
	"listMemberships":                        {Method: "GET", Path: "/v1/projects/{project_id}/memberships"},
	"grantRole":                              {Method: "POST", Path: "/v1/projects/{project_id}/memberships/grant"},
	"revokeRole":                             {Method: "POST", Path: "/v1/projects/{project_id}/memberships/revoke"},
	"listSessions":                           {Method: "GET", Path: "/v1/projects/{project_id}/sessions"},
	"revokeSession":                          {Method: "POST", Path: "/v1/projects/{project_id}/sessions/{session_id}/revoke"},
	"listPolicies":                           {Method: "GET", Path: "/v1/projects/{project_id}/collections/{id}/policies/{action}"},
	"replacePolicy":                          {Method: "PUT", Path: "/v1/projects/{project_id}/collections/{id}/policies/{action}"},
	"previewPolicy":                          {Method: "POST", Path: "/v1/projects/{project_id}/collections/{id}/policies/{action}/preview"},
	"listProjectAudit":                       {Method: "GET", Path: "/v1/projects/{project_id}/audit"},
	"listPlatformAudit":                      {Method: "GET", Path: "/v1/audit"},
}

// LookupOpenAPIOperation returns the method and path for an OpenAPI operation ID.
func LookupOpenAPIOperation(operationID string) (OpenAPIOperation, bool) {
	operation, ok := openAPIOperations[operationID]
	return operation, ok
}
