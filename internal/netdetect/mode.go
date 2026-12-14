package netdetect

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Mode string

const (
	ModeSatellite         Mode = "satellite"
	ModeSatelliteLossless Mode = "satellite-lossless"
	ModeMetered           Mode = "metered"
	ModeBroadbandDedup    Mode = "broadband-dedup"
	ModeBypass            Mode = "bypass"
)

type Status struct {
	EffectiveMode Mode   `json:"effective_mode"`
	Override      string `json:"override"`
	InitialRTO    int    `json:"initial_rto_ms"`
	WlanCost      string `json:"wlan_cost"`
	UpdatedAt     string `json:"updated_at"`
}

type Detector struct {
	overridePath string
	mu           sync.RWMutex
	status       Status
}

func DefaultOverridePath() string {
	la := os.Getenv("LOCALAPPDATA")
	if la == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "mode.override"
		}
		la = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(la, "tokzip", "mode.override")
}

func NewDetector(overridePath string) *Detector {
	if overridePath == "" {
		overridePath = DefaultOverridePath()
	}
	d := &Detector{overridePath: overridePath}
	d.Refresh()
	return d
}

func (d *Detector) Start(stop <-chan struct{}) {
	ticker := time.NewTicker(5 * time.Second)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				d.Refresh()
			}
		}
	}()
}

func (d *Detector) Status() Status {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.status
}

func (d *Detector) SetOverride(val string) error {
	val = strings.ToLower(strings.TrimSpace(val))
	switch val {
	case "", "auto", "satellite", "satellite-lossless", "metered", "broadband-dedup", "bypass":
	default:
		return os.ErrInvalid
	}
	if err := os.MkdirAll(filepath.Dir(d.overridePath), 0o755); err != nil {
		return err
	}
	if val == "" || val == "auto" {
		if err := os.WriteFile(d.overridePath, []byte("auto\n"), 0o644); err != nil {
			return err
		}
	} else {
		if err := os.WriteFile(d.overridePath, []byte(val+"\n"), 0o644); err != nil {
			return err
		}
	}
	d.Refresh()
	return nil
}

func (d *Detector) Refresh() {
	ov := "auto"
	if b, err := os.ReadFile(d.overridePath); err == nil {
		s := strings.ToLower(strings.TrimSpace(string(b)))
		if s != "" {
			ov = s
		}
	}

	rto, cost := probeWindowsNetState()
	eff := ModeBypass
	switch ov {
	case "satellite":
		eff = ModeSatellite
	case "satellite-lossless":
		eff = ModeSatelliteLossless
	case "metered":
		eff = ModeMetered
	case "broadband-dedup":
		eff = ModeBroadbandDedup
	case "bypass":
		eff = ModeBypass
	default:
		ov = "auto"
		if rto >= 1500 {
			eff = ModeSatellite
		} else if strings.EqualFold(cost, "Fixed") {
			eff = ModeMetered
		} else {
			eff = ModeBypass
		}
	}

	d.mu.Lock()
	d.status = Status{
		EffectiveMode: eff,
		Override:      ov,
		InitialRTO:    rto,
		WlanCost:      cost,
		UpdatedAt:     time.Now().Format(time.RFC3339),
	}
	d.mu.Unlock()
}

var (
	rtoRe  = regexp.MustCompile(`(?i)(?:Initial\s*RTO|RTO)\s*[:：]\s*(\d+)`)
	costRe = regexp.MustCompile(`(?i)(?:Cost|费用|计费)\s*[:：]\s*(\S+)`)
)

func runHidden(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	hideCmdWindow(cmd)
	return cmd.CombinedOutput()
}

func probeWindowsNetState() (rto int, cost string) {
	rto = 1000
	cost = "Unknown"
	if runtime.GOOS != "windows" {
		return rto, cost
	}

	if out, err := runHidden("netsh", "int", "tcp", "show", "global"); err == nil {
		if m := rtoRe.FindSubmatch(out); len(m) == 2 {
			if v, err := strconv.Atoi(string(m[1])); err == nil {
				rto = v
			}
		}
	}

	if out, err := runHidden("netsh", "wlan", "show", "interfaces"); err == nil {
		lines := strings.Split(string(out), "\n")
		var ssid string
		for _, ln := range lines {
			low := strings.ToLower(ln)
			if strings.Contains(low, "ssid") && !strings.Contains(low, "bssid") {
				if idx := strings.Index(ln, ":"); idx >= 0 {
					ssid = strings.TrimSpace(ln[idx+1:])
					break
				}
			}
		}
		if ssid != "" {
			if pout, err := runHidden("netsh", "wlan", "show", "profile", "name="+ssid); err == nil {
				for _, pln := range strings.Split(string(pout), "\n") {
					if m := costRe.FindStringSubmatch(pln); len(m) == 2 {
						c := strings.TrimSpace(m[1])
						if strings.Contains(strings.ToLower(c), "fixed") || strings.Contains(c, "固定") {
							cost = "Fixed"
						} else if strings.Contains(strings.ToLower(c), "unrestricted") || strings.Contains(c, "无限制") {
							cost = "Unrestricted"
						} else {
							cost = c
						}
						break
					}
				}
			}
		}
	}
	return rto, cost
}
