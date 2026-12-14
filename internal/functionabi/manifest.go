// Package functionabi contains the small standard-library-only contract
// shared by the server and the restricted function worker.
package functionabi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
)

const (
	ManifestVersion         = 1
	MaxManifestBytes        = 8192
	MaxArtifactBytes        = 700 << 10
	MinMemoryPages   uint32 = 2 // one reserved page plus the non-empty input page
	MaxMemoryPages   uint32 = 256
	MaxTimeoutMS     uint32 = 5000
	MaxOutputBytes   uint32 = 1 << 20
)

var (
	ErrInvalid        = errors.New("invalid function manifest or artifact")
	entrypointPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
)

type Manifest struct {
	ABIVersion   int      `json:"abi_version"`
	Entrypoint   string   `json:"entrypoint"`
	Capabilities []string `json:"capabilities"`
}

type InvocationManifest struct {
	ABIVersion   int      `json:"abi_version"`
	Entrypoint   string   `json:"entrypoint"`
	Capabilities []string `json:"capabilities"`
	MemoryPages  uint32   `json:"memory_pages"`
	TimeoutMS    uint32   `json:"timeout_ms"`
	MaxOutput    uint32   `json:"max_output_bytes"`
	HostCalls    uint32   `json:"max_host_calls"`
}

func ParseManifest(raw []byte) (Manifest, error) {
	if len(raw) == 0 || len(raw) > MaxManifestBytes || hasDuplicateKey(raw) {
		return Manifest{}, ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var m Manifest
	if d.Decode(&m) != nil || requireEOF(d) != nil || m.ABIVersion != ManifestVersion || !entrypointPattern.MatchString(m.Entrypoint) || m.Capabilities == nil || len(m.Capabilities) != 0 {
		return Manifest{}, ErrInvalid
	}
	return m, nil
}

func ParseInvocationManifest(raw []byte) (InvocationManifest, error) {
	if len(raw) == 0 || len(raw) > MaxManifestBytes || hasDuplicateKey(raw) {
		return InvocationManifest{}, ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var m InvocationManifest
	if d.Decode(&m) != nil || requireEOF(d) != nil || m.ABIVersion != ManifestVersion || !entrypointPattern.MatchString(m.Entrypoint) || m.Capabilities == nil || len(m.Capabilities) != 0 || m.MemoryPages < MinMemoryPages || m.MemoryPages > MaxMemoryPages || m.TimeoutMS == 0 || m.TimeoutMS > MaxTimeoutMS || m.MaxOutput == 0 || m.MaxOutput > MaxOutputBytes || m.HostCalls != 0 {
		return InvocationManifest{}, ErrInvalid
	}
	return m, nil
}

func ValidateArtifact(data []byte) error {
	if len(data) < 8 || len(data) > MaxArtifactBytes || !bytes.Equal(data[:4], []byte{0, 0x61, 0x73, 0x6d}) || !bytes.Equal(data[4:8], []byte{1, 0, 0, 0}) {
		return ErrInvalid
	}
	return nil
}

func requireEOF(d *json.Decoder) error {
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return ErrInvalid
	}
	return nil
}

func hasDuplicateKey(raw []byte) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	seen := make(map[string]struct{}, 8)
	for d.More() {
		tok, err = d.Token()
		key, ok := tok.(string)
		if err != nil || !ok {
			return false
		}
		if _, ok := seen[key]; ok {
			return true
		}
		seen[key] = struct{}{}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return false
		}
	}
	return false
}
