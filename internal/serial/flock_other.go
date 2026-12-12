//go:build !linux

package serial

import "io"

func acquirePortLock(_ string) (io.Closer, error) {
	return nil, nil
}
