//go:build windows

package discovery

import bugserial "go.bug.st/serial"

func defaultEnumeratePorts() ([]string, error) {
	return bugserial.GetPortsList()
}
