#!/usr/bin/env bash
# Verified Linux amd64 tools used by the API compatibility and generation checks.
set -euo pipefail
destination=${1:?pass a destination directory}
mkdir -p "$destination"/{bin,include}
download() {
    curl --fail --silent --show-error --location --retry 3 "$1" -o "$2"
    printf '%s  %s\n' "$3" "$2" | sha256sum --check --status
}
download https://github.com/protocolbuffers/protobuf/releases/download/v36.2/protoc-36.2-linux-x86_64.zip \
    "$destination/protoc.zip" 121f6c7afe1d4d0e3ea6aab9432038599250134cbf4474cb1167d2c7decd4278
unzip -qo "$destination/protoc.zip" 'bin/protoc' 'include/*' -d "$destination"
download https://github.com/bufbuild/buf/releases/download/v1.76.0/buf-Linux-x86_64 \
    "$destination/bin/buf" a5207dc47826c273d84ce310b803e802c44d5de7d00e999ab3f240905696a0b8
chmod +x "$destination/bin/buf"
download https://github.com/oasdiff/oasdiff/releases/download/v1.42.0/oasdiff_1.42.0_linux_amd64.tar.gz \
    "$destination/oasdiff.tar.gz" 38e86350eac8a1cb6e0dfe2e87b0fee04ebb44f552e2db693ce7284cbaed9462
tar xzf "$destination/oasdiff.tar.gz" -C "$destination/bin" oasdiff
