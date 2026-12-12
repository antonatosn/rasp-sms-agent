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

	// Point sysfs device path directly to usbIface (or fall back if OS disallows symlinks).
	deviceDir := filepath.Join(sysTTY, "ttyUSB0", "device")
	if err := os.Symlink(usbIface, deviceDir); err != nil {
		_ = os.MkdirAll(deviceDir, 0o755)
		_ = os.WriteFile(filepath.Join(deviceDir, "idVendor"), []byte("1a86\n"), 0o644)
		_ = os.WriteFile(filepath.Join(deviceDir, "idProduct"), []byte("7523\n"), 0o644)
		_ = os.WriteFile(filepath.Join(deviceDir, "product"), []byte("USB2.0-Serial\n"), 0o644)
	}

	// Also verify parent-walk fallback when device directory has no idVendor/idProduct.
	ttyFile1 := filepath.Join(devDir, "ttyUSB1")
	_ = os.WriteFile(ttyFile1, nil, 0o600)
	_ = os.MkdirAll(filepath.Join(sysTTY, "ttyUSB1", "device"), 0o755)

	// Verify overlapping globs, empty glob, and invalid glob pattern are handled cleanly.
	sc := NewScanner([]string{
		"",
		"[invalid-glob",
		filepath.Join(devDir, "ttyUSB*"),
		filepath.Join(devDir, "ttyUSB0"),
	})
	sc.SysTTYDir = sysTTY
	ports := sc.Scan()
	if len(ports) != 2 {
		t.Fatalf("expected 2 deduplicated ports, got %d: %+v", len(ports), ports)
	}
	if ports[0].TTYName != "ttyUSB0" || ports[0].USBVID != "1a86" || ports[0].USBPID != "7523" || ports[0].USBProduct != "USB2.0-Serial" {
		t.Fatalf("unexpected port[0] info: %+v", ports[0])
	}
	if ports[1].TTYName != "ttyUSB1" || ports[1].USBVID != "" {
		t.Fatalf("unexpected port[1] info: %+v", ports[1])
	}
}

func TestNewScannerDefaultsAndNoSysfs(t *testing.T) {
	sc := NewScanner(nil)
	if len(sc.Globs) == 0 || sc.SysTTYDir != "/sys/class/tty" {
		t.Fatalf("unexpected default scanner: %+v", sc)
	}

	tmp := t.TempDir()
	tty := filepath.Join(tmp, "ttyACM0")
	_ = os.WriteFile(tty, nil, 0o600)
	sc2 := NewScanner([]string{filepath.Join(tmp, "ttyACM*")})
	sc2.SysTTYDir = ""
	ports := sc2.Scan()
	if len(ports) != 1 || ports[0].TTYName != "ttyACM0" || ports[0].USBPath != "" {
		t.Fatalf("unexpected scan without sysfs: %+v", ports)
	}

	// Verify ScanWithCache reuses known PortInfo metadata without re-reading sysfs.
	cached := map[string]PortInfo{
		tty: {Path: tty, TTYName: "ttyACM0", USBVID: "cached-vid", USBPID: "cached-pid"},
	}
	portsCached := sc2.ScanWithCache(cached)
	if len(portsCached) != 1 || portsCached[0].USBVID != "cached-vid" {
		t.Fatalf("expected cached PortInfo reuse, got %+v", portsCached)
	}

	// Verify Windows-style COM* virtual port enumeration path.
	scCOM := NewScanner([]string{"COM*"})
	scCOM.SysTTYDir = ""
	scCOM.EnumeratePorts = func() ([]string, error) {
		return []string{"COM10", "COM3", "COM3", "LPT1"}, nil
	}
	comPorts := scCOM.Scan()
	if len(comPorts) != 2 || comPorts[0].Path != "COM10" || comPorts[1].Path != "COM3" {
		t.Fatalf("unexpected COM* enumeration result: %+v", comPorts)
	}
}
