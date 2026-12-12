package discovery

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScannerGlobsAndSysfs(t *testing.T) {
	tmp := t.TempDir()
	devDir := filepath.Join(tmp, "dev")
	sysTTY := filepath.Join(tmp, "sys", "class", "tty")
	usbDev := filepath.Join(tmp, "sys", "devices", "usb1", "1-1.3")
	usbIface := filepath.Join(usbDev, "1-1.3-iface0", "ttyUSB0")

	for _, d := range []string{devDir, filepath.Join(sysTTY, "ttyUSB0"), usbIface} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ttyFile := filepath.Join(devDir, "ttyUSB0")
	if err := os.WriteFile(ttyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(usbDev, "idVendor"), []byte("1a86\n"), 0o644)
	_ = os.WriteFile(filepath.Join(usbDev, "idProduct"), []byte("7523\n"), 0o644)
	_ = os.WriteFile(filepath.Join(usbDev, "product"), []byte("USB2.0-Serial\n"), 0o644)

	// Point sysfs device path directly to usbIface (works on Windows without symlink privileges if dir exists,
	// or create symlink if OS permits).
	deviceDir := filepath.Join(sysTTY, "ttyUSB0", "device")
	if err := os.Symlink(usbIface, deviceDir); err != nil {
		// Windows without Developer Mode may disallow symlinks; write directly in deviceDir to still test scan
		_ = os.MkdirAll(deviceDir, 0o755)
		_ = os.WriteFile(filepath.Join(deviceDir, "idVendor"), []byte("1a86\n"), 0o644)
		_ = os.WriteFile(filepath.Join(deviceDir, "idProduct"), []byte("7523\n"), 0o644)
		_ = os.WriteFile(filepath.Join(deviceDir, "product"), []byte("USB2.0-Serial\n"), 0o644)
	}

	sc := NewScanner([]string{filepath.Join(devDir, "ttyUSB*")})
	sc.SysTTYDir = sysTTY
	ports := sc.Scan()
	if len(ports) != 1 {
		t.Fatalf("expected 1 port, got %d", len(ports))
	}
	if ports[0].TTYName != "ttyUSB0" || ports[0].USBVID != "1a86" || ports[0].USBPID != "7523" || ports[0].USBProduct != "USB2.0-Serial" {
		t.Fatalf("unexpected port info: %+v", ports[0])
	}
}
