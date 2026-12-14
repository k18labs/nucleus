//go:build !linux || (!amd64 && !arm64)

package functionworker

import "io"

func Run(io.Reader, io.Writer) error { return ErrUnavailable }
