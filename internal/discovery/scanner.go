// Package discovery scans OS serial device nodes and Linux sysfs USB metadata
// natively without udev rules or static device symlinks.
package discovery

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	USBParent  string // Canonical parent USB device dir (identifies multi-interface LTE modems)
}

// Scanner discovers candidate serial ports natively without udev rules or symlinks.
type Scanner struct {
	Globs     []string
	SysTTYDir string // Defaults to "/sys/class/tty"
	// EnumeratePorts optionally overrides OS serial port enumeration (used for COM* on Windows).
	EnumeratePorts func() ([]string, error)
}

// NewScanner creates a Scanner for the given device globs (e.g. /dev/ttyUSB*, /dev/ttyACM*, or COM* on Windows).
func NewScanner(globs []string) *Scanner {
	if len(globs) == 0 {
		if runtime.GOOS == "windows" {
			globs = []string{"COM*"}
		} else {
			globs = []string{"/dev/ttyUSB*", "/dev/ttyACM*"}
		}
	}
	return &Scanner{
		Globs:          slices.Clone(globs),
		SysTTYDir:      "/sys/class/tty",
		EnumeratePorts: defaultEnumeratePorts,
	}
}

// Scan returns all currently existing serial device paths matching Globs, enriched with USB metadata.
func (s *Scanner) Scan() []PortInfo {
	return s.ScanWithCache(nil)
}

// ScanWithCache discovers serial ports like Scan, reusing cached PortInfo entries
// for already-known paths to avoid redundant sysfs symlink and directory walks.
func (s *Scanner) ScanWithCache(known map[string]PortInfo) []PortInfo {
	seen := make(map[string]struct{})
	var paths []string
	var osPorts []string
	osPortsLoaded := false

	for _, pattern := range s.Globs {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		if isVirtualPortPattern(pattern) {
			if !osPortsLoaded {
				osPortsLoaded = true
				if fn := s.EnumeratePorts; fn != nil {
					if list, err := fn(); err == nil {
						osPorts = list
					}
				}
			}
			for _, candidate := range osPorts {
				matched, err := filepath.Match(strings.ToUpper(pattern), strings.ToUpper(candidate))
				if err != nil || !matched {
					continue
				}
				if _, ok := seen[candidate]; ok {
					continue
				}
				seen[candidate] = struct{}{}
				paths = append(paths, candidate)
			}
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
	slices.Sort(paths)

	out := make([]PortInfo, 0, len(paths))
	for _, p := range paths {
		if known != nil {
			if cached, ok := known[p]; ok {
				out = append(out, cached)
				continue
			}
		}
		info := PortInfo{
			Path:    p,
			TTYName: filepath.Base(p),
		}
		s.enrichSysfs(&info)
		out = append(out, info)
	}
	return out
}

func isVirtualPortPattern(pattern string) bool {
	up := strings.ToUpper(pattern)
	return strings.HasPrefix(up, "COM") && !strings.ContainsAny(pattern, `/\`)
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
	for range 6 {
		if root, err := os.OpenRoot(cur); err == nil {
			vidBytes, errV := root.ReadFile("idVendor")
			pidBytes, errP := root.ReadFile("idProduct")
			if errV == nil && errP == nil {
				info.USBVID = strings.TrimSpace(string(vidBytes))
				info.USBPID = strings.TrimSpace(string(pidBytes))
				info.USBParent = cur
				if prodBytes, errProd := root.ReadFile("product"); errProd == nil {
					info.USBProduct = strings.TrimSpace(string(prodBytes))
				}
				_ = root.Close()
				return
			}
			_ = root.Close()
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
}
