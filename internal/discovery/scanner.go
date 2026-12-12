package discovery

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// PortInfo describes a discovered serial port and optional Linux sysfs USB metadata.
type PortInfo struct {
	Path       string
	TTYName    string
	USBVID     string
	USBPID     string
	USBProduct string
	USBPath    string
	USBParent  string // Canonical parent USB device dir (used to identify multi-interface LTE modems)
}

// Scanner discovers candidate serial ports natively without udev rules or symlinks.
type Scanner struct {
	Globs     []string
	SysTTYDir string // Defaults to "/sys/class/tty"
}

// NewScanner creates a Scanner for the given device globs (e.g. /dev/ttyUSB*, /dev/ttyACM*).
func NewScanner(globs []string) *Scanner {
	if len(globs) == 0 {
		globs = []string{"/dev/ttyUSB*", "/dev/ttyACM*"}
	}
	return &Scanner{
		Globs:     globs,
		SysTTYDir: "/sys/class/tty",
	}
}

// Scan returns all currently existing serial device paths matching Globs, enriched with USB metadata.
func (s *Scanner) Scan() []PortInfo {
	seen := make(map[string]struct{})
	var paths []string

	for _, pattern := range s.Globs {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, m := range matches {
			if _, ok := seen[m]; ok {
				continue
			}
			seen[m] = struct{}{}
			paths = append(paths, m)
		}
	}
	sort.Strings(paths)

	out := make([]PortInfo, 0, len(paths))
	for _, p := range paths {
		ttyName := filepath.Base(p)
		info := PortInfo{
			Path:    p,
			TTYName: ttyName,
		}
		s.enrichSysfs(&info)
		out = append(out, info)
	}
	return out
}

func (s *Scanner) enrichSysfs(info *PortInfo) {
	if s.SysTTYDir == "" {
		return
	}
	devLink := filepath.Join(s.SysTTYDir, info.TTYName, "device")
	realPath, err := filepath.EvalSymlinks(devLink)
	if err != nil {
		return
	}
	info.USBPath = realPath

	cur := realPath
	for i := 0; i < 6; i++ {
		vidBytes, errV := os.ReadFile(filepath.Join(cur, "idVendor"))
		pidBytes, errP := os.ReadFile(filepath.Join(cur, "idProduct"))
		if errV == nil && errP == nil {
			info.USBVID = strings.TrimSpace(string(vidBytes))
			info.USBPID = strings.TrimSpace(string(pidBytes))
			info.USBParent = cur
			if prodBytes, errProd := os.ReadFile(filepath.Join(cur, "product")); errProd == nil {
				info.USBProduct = strings.TrimSpace(string(prodBytes))
			}
			return
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
}
