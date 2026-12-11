#!/usr/bin/env bash
# Run at the repository root with the versions in api/proto/README.md.
set -euo pipefail
test "$(protoc --version)" = 'libprotoc 36.2'
test "$(protoc-gen-go --version)" = 'protoc-gen-go v1.36.12'
test "$(protoc-gen-go-grpc --version)" = 'protoc-gen-go-grpc 1.6.2'
python3 api/generate_admin_openapi.py
python3 api/generate_storage_openapi.py
python3 sdk/go/generate_contracts.py
python3 sdk/go/generate_contracts.py --check
(
  cd api/proto
  protoc -I . --go_out=. --go_opt=paths=source_relative \
    --go-grpc_out=. --go-grpc_opt=paths=source_relative nucleus/v1/database.proto
)
npm run generate:sdk
npm run build:console
