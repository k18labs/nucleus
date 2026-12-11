package functions

import "github.com/k18labs/nucleus/internal/functionabi"

const (
	ManifestVersion        = functionabi.ManifestVersion
	MaxManifestBytes       = functionabi.MaxManifestBytes
	MaxArtifactBytes       = functionabi.MaxArtifactBytes
	MaxFunctionMemoryPages = functionabi.MaxMemoryPages
	MaxFunctionTimeoutMS   = functionabi.MaxTimeoutMS
	MaxFunctionOutputBytes = functionabi.MaxOutputBytes
)

var ErrInvalid = functionabi.ErrInvalid

type Manifest = functionabi.Manifest
type InvocationManifest = functionabi.InvocationManifest

func ParseManifest(raw []byte) (Manifest, error) { return functionabi.ParseManifest(raw) }
func ParseInvocationManifest(raw []byte) (InvocationManifest, error) {
	return functionabi.ParseInvocationManifest(raw)
}
func ValidateArtifact(data []byte) error { return functionabi.ValidateArtifact(data) }
