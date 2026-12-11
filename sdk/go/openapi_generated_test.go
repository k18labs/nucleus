package nucleus

import "testing"

func TestOpenAPIOperationRegistryContainsImplementedSDKContracts(t *testing.T) {
	for _, name := range []string{
		"login", "refresh", "logout", "getMe", "listCollections", "listRecords",
		"createRecord", "getRecord", "updateRecord", "deleteRecord", "listBuckets",
		"createBucket", "uploadObject", "listObjects", "downloadObject", "deleteObject",
		"createDownloadURL", "listBucketPolicies", "replaceBucketPolicies", "listFunctions",
		"listFunctionRevisions", "listSecrets", "createSecret", "createSecretVersion", "revokeSecret",
	} {
		operation, ok := LookupOpenAPIOperation(name)
		if !ok {
			t.Errorf("OpenAPI operation %q missing from generated registry", name)
			continue
		}
		if operation.Method == "" || operation.Path == "" {
			t.Errorf("OpenAPI operation %q has incomplete registry entry: %+v", name, operation)
		}
	}
}
