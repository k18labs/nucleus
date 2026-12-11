package functions

import (
	"bytes"
	"errors"
	"testing"
)

func TestParseManifestAcceptsCapabilityFreeV1(t *testing.T) {
	manifest, err := ParseManifest([]byte(`{"abi_version":1,"entrypoint":"handle","capabilities":[]}`))
	if err != nil || manifest.ABIVersion != 1 || manifest.Entrypoint != "handle" || len(manifest.Capabilities) != 0 {
		t.Fatalf("ParseManifest() = %+v, %v", manifest, err)
	}
}

func TestParseInvocationManifestBounds(t *testing.T) {
	valid := []byte(`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":256,"timeout_ms":5000,"max_output_bytes":1048576,"max_host_calls":0}`)
	if _, err := ParseInvocationManifest(valid); err != nil {
		t.Fatalf("valid bounded manifest: %v", err)
	}
	invalid := []string{
		`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":257,"timeout_ms":1,"max_output_bytes":1,"max_host_calls":0}`,
		`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":1,"timeout_ms":1,"max_output_bytes":1,"max_host_calls":0}`,
		`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":1,"timeout_ms":5001,"max_output_bytes":1,"max_host_calls":0}`,
		`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":1,"timeout_ms":1,"max_output_bytes":1,"max_host_calls":1}`,
		`{"abi_version":1,"entrypoint":"run","capabilities":["network"],"memory_pages":1,"timeout_ms":1,"max_output_bytes":1,"max_host_calls":0}`,
		`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":1,"timeout_ms":1,"max_output_bytes":1,"max_host_calls":0,"extra":true}`,
	}
	for _, raw := range invalid {
		if _, err := ParseInvocationManifest([]byte(raw)); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseInvocationManifest(%s) error = %v", raw, err)
		}
	}
}

func TestParseManifestRejectsUnknownFieldsCapabilitiesAndMalformedJSON(t *testing.T) {
	for _, value := range []string{
		`{"abi_version":1,"entrypoint":"handle","capabilities":[],"extra":true}`,
		`{"abi_version":1,"entrypoint":"handle","capabilities":["secret.read"]}`,
		`{"abi_version":2,"entrypoint":"handle","capabilities":[]}`,
		`{"abi_version":1,"entrypoint":"handle","capabilities":[]}{}`,
		`{"abi_version":1,"entrypoint":"handle","capabilities":null}`,
		`{"abi_version":2,"abi_version":1,"entrypoint":"handle","capabilities":[]}`,
		`{"abi_version":1,"entrypoint":"bad entry","capabilities":[]}`,
	} {
		if _, err := ParseManifest([]byte(value)); err == nil {
			t.Errorf("ParseManifest(%s) unexpectedly succeeded", value)
		}
	}
	if _, err := ParseManifest(bytes.Repeat([]byte("x"), MaxManifestBytes+1)); err == nil {
		t.Fatal("oversized manifest unexpectedly succeeded")
	}
}

func TestValidateArtifactBoundsAndChecksWASMHeader(t *testing.T) {
	valid := []byte{0, 'a', 's', 'm', 1, 0, 0, 0}
	if err := ValidateArtifact(valid); err != nil {
		t.Fatalf("ValidateArtifact(valid) = %v", err)
	}
	for _, data := range [][]byte{nil, []byte("not wasm"), {0, 'a', 's', 'm', 2, 0, 0, 0}, bytes.Repeat([]byte{0}, MaxArtifactBytes+1)} {
		if err := ValidateArtifact(data); err == nil {
			t.Errorf("ValidateArtifact(%d bytes) unexpectedly succeeded", len(data))
		}
	}
}
