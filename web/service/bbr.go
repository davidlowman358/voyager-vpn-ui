package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// bbrDropInPath is the same sysctl drop-in deploy.sh writes, so the panel
	// switch and the installer agree on one source of truth across reboots.
	bbrDropInPath = "/etc/sysctl.d/99-voyager-bbr.conf"
	bbrDropInBody = "net.core.default_qdisc=fq\nnet.ipv4.tcp_congestion_control=bbr\n"
)

// Kept as variables (not consts) so tests can point them at temp files.
var (
	bbrCongestionPath = "/proc/sys/net/ipv4/tcp_congestion_control"
	bbrQdiscPath      = "/proc/sys/net/core/default_qdisc"
	bbrAvailablePath  = "/proc/sys/net/ipv4/tcp_available_congestion_control"
)

// BBRState is the host's TCP congestion-control state for the settings panel.
type BBRState struct {
	Available   bool   `json:"available"`   // this host exposes the Linux TCP sysctls
	Supported   bool   `json:"supported"`   // the kernel offers bbr (built in or as tcp_bbr module)
	Enabled     bool   `json:"enabled"`     // tcp_congestion_control is currently bbr
	Persistent  bool   `json:"persistent"`  // sysctl drop-in exists, so the choice survives reboot
	Congestion  string `json:"congestion"`  // current tcp_congestion_control
	Qdisc       string `json:"qdisc"`       // current default_qdisc
	AvailableCC string `json:"availableCC"` // algorithms the kernel reports right now
	CanManage   bool   `json:"canManage"`   // caller may toggle (filled in by the controller)
}

// BBRService reads and toggles Linux TCP BBR (+ fq) for the whole host.
type BBRService struct{}

func readSysctlFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func hostHasWord(list, word string) bool {
	for _, field := range strings.Fields(list) {
		if field == word {
			return true
		}
	}
	return false
}

// bbrModuleLoadable reports whether the tcp_bbr module resolves on this kernel.
// `modprobe -n` only resolves the dependency tree and prints its plan; it does
// not load anything, so it is safe from a read-only status call.
func bbrModuleLoadable() bool {
	modprobe, err := exec.LookPath("modprobe")
	if err != nil {
		return false
	}
	return exec.Command(modprobe, "-n", "tcp_bbr").Run() == nil
}

func bbrDropInPresent() bool {
	data, err := os.ReadFile(bbrDropInPath)
	if err != nil {
		return false
	}
	body := string(data)
	return strings.Contains(body, "tcp_congestion_control=bbr") &&
		strings.Contains(body, "default_qdisc=fq")
}

// State reports the host's current configuration.
func (s *BBRService) State() BBRState {
	st := BBRState{
		Congestion:  readSysctlFile(bbrCongestionPath),
		Qdisc:       readSysctlFile(bbrQdiscPath),
		AvailableCC: readSysctlFile(bbrAvailablePath),
	}
	st.Available = st.Congestion != ""
	if !st.Available {
		return st
	}
	st.Supported = hostHasWord(st.AvailableCC, "bbr") || bbrModuleLoadable()
	st.Enabled = st.Congestion == "bbr"
	st.Persistent = bbrDropInPresent()
	return st
}

// applySysctl writes one sysctl key through `sysctl -w` and falls back to
// writing the /proc file directly (some minimal images ship without procps).
func applySysctl(key, value, procPath string) error {
	if sysctl, err := exec.LookPath("sysctl"); err == nil {
		if werr := exec.Command(sysctl, "-w", key+"="+value).Run(); werr == nil {
			return nil
		}
		// Fall through to the /proc write; it is the authoritative interface anyway.
	}
	if err := os.WriteFile(procPath, []byte(value+"\n"), 0o644); err != nil {
		return fmt.Errorf("set %s=%s: %w", key, value, err)
	}
	return nil
}

// Set turns BBR (+ fq) on or off for the whole host. Changes apply immediately
// and, when enabled, persist across reboots through the sysctl drop-in. Must
// run as root.
func (s *BBRService) Set(enabled bool) error {
	st := s.State()
	if !st.Available {
		return fmt.Errorf("BBR is only available on Linux hosts")
	}
	if enabled {
		return s.enable(st)
	}
	return s.disable(st)
}

func (s *BBRService) enable(st BBRState) error {
	if !hostHasWord(st.AvailableCC, "bbr") {
		if modprobe, err := exec.LookPath("modprobe"); err == nil {
			_ = exec.Command(modprobe, "tcp_bbr").Run()
		}
		st = s.State()
	}
	if !hostHasWord(st.AvailableCC, "bbr") {
		return fmt.Errorf("this kernel does not offer the bbr congestion-control module")
	}

	if err := os.MkdirAll(filepath.Dir(bbrDropInPath), 0o755); err != nil {
		return fmt.Errorf("create sysctl.d: %w", err)
	}
	if err := os.WriteFile(bbrDropInPath, []byte(bbrDropInBody), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", bbrDropInPath, err)
	}
	if err := applySysctl("net.core.default_qdisc", "fq", bbrQdiscPath); err != nil {
		return err
	}
	if err := applySysctl("net.ipv4.tcp_congestion_control", "bbr", bbrCongestionPath); err != nil {
		return err
	}
	if after := s.State(); !after.Enabled {
		return fmt.Errorf("kernel refused tcp_congestion_control=bbr (current: %s)", after.Congestion)
	}
	return nil
}

func (s *BBRService) disable(st BBRState) error {
	if err := os.Remove(bbrDropInPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", bbrDropInPath, err)
	}
	if !st.Enabled {
		return nil
	}

	// Hand the host back to the distro default: cubic when the kernel offers it,
	// otherwise any non-bbr algorithm that is available.
	fallback := "cubic"
	if !hostHasWord(st.AvailableCC, fallback) {
		fallback = "reno"
		for _, name := range strings.Fields(st.AvailableCC) {
			if name != "bbr" {
				fallback = name
				break
			}
		}
	}
	if err := applySysctl("net.ipv4.tcp_congestion_control", fallback, bbrCongestionPath); err != nil {
		return err
	}
	_ = applySysctl("net.core.default_qdisc", "fq_codel", bbrQdiscPath)
	if after := s.State(); after.Enabled {
		return fmt.Errorf("kernel refused to leave bbr (current: %s)", after.Congestion)
	}
	return nil
}
