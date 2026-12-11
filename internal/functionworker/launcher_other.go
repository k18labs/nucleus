//go:build !linux || (!amd64 && !arm64)

package functionworker

import "context"

func Invoke(context.Context, []byte, []byte, []byte) ([]byte, error) { return nil, ErrUnavailable }
