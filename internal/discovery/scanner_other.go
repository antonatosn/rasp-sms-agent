//go:build !windows

package discovery

func defaultEnumeratePorts() ([]string, error) {
	return nil, nil
}
