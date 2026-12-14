# Storage API example

This example shows the storage display-key header encoding used by the SDK. The object key is display metadata only; it never selects a filesystem path.

Use a project-scoped access token and a bucket created through the REST API. Keep the token in your shell environment and avoid placing real credentials in scripts or shell history.

```sh
# RFC 8187 UTF-8 extended value for: reports/naïve-100%-📦.txt
# (The TypeScript SDK performs this encoding automatically.)
KEY="UTF-8''reports%2Fna%C3%AFve-100%25-%F0%9F%93%A6.txt"
SIZE=$(wc -c < report.txt | tr -d ' ')

curl --fail-with-body -X POST "$NUCLEUS_URL/v1/projects/$PROJECT_ID/buckets/$BUCKET_ID/uploads" \
  -H "Authorization: Bearer $NUCLEUS_TOKEN" \
  -H "X-Upload-Size: $SIZE" \
  -H "X-Object-Key: $KEY" \
  -H 'Content-Type: application/octet-stream' \
  --data-binary @report.txt
```

Consult the generated [OpenAPI contract](../../api/openapi.yaml) for the exact current routes and responses. Download through the authenticated object endpoint or use the short-lived signed download ticket returned by the API. Treat a signed URL as a bearer secret: anyone holding it may use it until it expires or is invalidated.
