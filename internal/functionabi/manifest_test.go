package functionabi

import "testing"

func FuzzParseManifest(f *testing.F) {
	f.Add([]byte(`{"abi_version":1,"entrypoint":"run","capabilities":[]}`))
	f.Add([]byte(`{"abi_version":1,"abi_version":1,"entrypoint":"run","capabilities":[]}`))
	f.Add([]byte(`{"abi_version":1,"entrypoint":"run","capabilities":[],"unknown":true}`))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, raw []byte) {
		manifest, err := ParseManifest(raw)
		if err != nil {
			return
		}
		if manifest.ABIVersion != ManifestVersion || !entrypointPattern.MatchString(manifest.Entrypoint) || manifest.Capabilities == nil || len(manifest.Capabilities) != 0 {
			t.Fatalf("accepted manifest violates ABI invariants: %+v", manifest)
		}
	})
}

func FuzzParseInvocationManifest(f *testing.F) {
	f.Add([]byte(`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":2,"timeout_ms":1,"max_output_bytes":1,"max_host_calls":0}`))
	f.Add([]byte(`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":4294967295,"timeout_ms":5001,"max_output_bytes":1048577,"max_host_calls":1}`))
	f.Add([]byte(`{"abi_version":1,"entrypoint":"run","capabilities":[],"memory_pages":2,"memory_pages":3,"timeout_ms":1,"max_output_bytes":1,"max_host_calls":0}`))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, raw []byte) {
		manifest, err := ParseInvocationManifest(raw)
		if err != nil {
			return
		}
		if manifest.ABIVersion != ManifestVersion || !entrypointPattern.MatchString(manifest.Entrypoint) || manifest.Capabilities == nil || len(manifest.Capabilities) != 0 || manifest.MemoryPages < MinMemoryPages || manifest.MemoryPages > MaxMemoryPages || manifest.TimeoutMS == 0 || manifest.TimeoutMS > MaxTimeoutMS || manifest.MaxOutput == 0 || manifest.MaxOutput > MaxOutputBytes || manifest.HostCalls != 0 {
			t.Fatalf("accepted invocation manifest violates ABI invariants: %+v", manifest)
		}
	})
}

func FuzzValidateArtifact(f *testing.F) {
	f.Add([]byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0})
	f.Add([]byte("not wasm"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, artifact []byte) {
		if err := ValidateArtifact(artifact); err == nil && (len(artifact) < 8 || len(artifact) > MaxArtifactBytes || string(artifact[:4]) != "\x00asm" || string(artifact[4:8]) != "\x01\x00\x00\x00") {
			t.Fatalf("accepted invalid wasm header of length %d", len(artifact))
		}
	})
}
