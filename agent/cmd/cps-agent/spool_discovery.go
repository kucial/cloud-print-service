package main

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"

	"github.com/kucial/cloud-print-service/pkg/printer"
)

// Only the spooler helper sees queue names. Its caller holds a fingerprint of
// the whole binding, so renaming or redirecting a queue invalidates old work.
type spoolRoute struct {
	name, port, driver string
	path, deviceID     string
}

type spoolBinding struct {
	Key, Model, Token string
	queue             string // deliberately excluded from the helper's JSON
}

var usbMonitorPort = regexp.MustCompile(`(?i)^USB[0-9]{3,}$`)

// EnumPorts can report Dynamic Print Monitor even on systems without a
// USB Monitor cache. Never trust the port name alone.
type usbPortMonitor uint8

const (
	unsupportedMonitor usbPortMonitor = iota
	usbMonitor
	dynamicMonitor
)

type usbPortMonitors map[string]usbPortMonitor

func (m usbPortMonitors) add(port, monitor string) {
	port = strings.ToUpper(port)
	if !usbMonitorPort.MatchString(port) {
		return
	}
	if _, duplicate := m[port]; duplicate {
		m[port] = unsupportedMonitor // ambiguous even if a later entry has a supported monitor
		return
	}
	switch strings.ToLower(monitor) {
	case "usb monitor":
		m[port] = usbMonitor
	case "dynamic print monitor":
		m[port] = dynamicMonitor
	default:
		m[port] = unsupportedMonitor
	}
}

// A number is only useful when Windows associates it with a specific
// present interface. Reject duplicate associations and conflicting caches.
func (monitor usbPortMonitor) bindInterfacePort(r *spoolRoute, ports map[string]string) bool {
	if monitor == unsupportedMonitor {
		return false
	}
	var matched string
	for path, port := range ports {
		if !strings.EqualFold(r.port, port) {
			if r.matches(path) {
				return false
			}
			continue
		}
		if matched != "" || usbInstanceID(path) == "" {
			return false
		}
		if (r.path != "" || r.deviceID != "") && !r.matches(path) {
			return false
		}
		matched = path
	}
	if matched != "" {
		r.path = matched
		return true
	}
	// Only USB Monitor can rely on a cached identity without a live port
	// number. bindSpoolRoutes still checks that the interface is present.
	return monitor == usbMonitor && (r.path != "" || r.deviceID != "")
}

func (r spoolRoute) matches(path string) bool {
	id := usbInstanceID(path)
	if id == "" || (r.path == "" && r.deviceID == "") {
		return false
	}
	return (r.path == "" || strings.EqualFold(r.path, path)) &&
		(r.deviceID == "" || strings.EqualFold(r.deviceID, id))
}

// Resolve the entire inventory before applying the user's selection. A second
// queue on the same device, or a key collision, must never become a tie-break.
func bindSpoolRoutes(routes []spoolRoute, paths []string) []spoolBinding {
	keys := map[string]int{}
	for _, path := range paths {
		keys[strings.ToLower(usbKey(instanceKey(path)))]++
	}
	var matches []spoolBinding
	counts := map[string]int{}
	for _, r := range routes {
		switch strings.ToLower(strings.TrimSpace(r.driver)) {
		case "microsoft print to pdf", "microsoft xps document writer", "microsoft xps document writer v4", "microsoft shared fax driver", "fax":
			continue
		}
		if !usbMonitorPort.MatchString(r.port) || r.name == "" {
			continue
		}
		for _, path := range paths {
			if !r.matches(path) {
				continue
			}
			key := usbKey(instanceKey(path))
			if keys[strings.ToLower(key)] != 1 || key == "" {
				continue
			}
			model := strings.TrimSpace(r.driver)
			if model == "" {
				model = "USB printer " + key
			}
			fingerprint := strings.Join([]string{r.name, r.port, r.driver, path}, "\x00")
			token := fmt.Sprintf("%x", sha256.Sum256([]byte(fingerprint)))
			matches = append(matches, spoolBinding{key, model, token, r.name})
			counts[key]++
		}
	}
	out := matches[:0]
	for _, b := range matches {
		if counts[b.Key] == 1 {
			out = append(out, b)
		}
	}
	return out
}

// A driver name is a display hint, not evidence that the printer accepts
// arbitrary RAW formats. Only map exact, known models and language variants.
func (b spoolBinding) printer() discoveredPrinter {
	d := discoveredPrinter{Key: b.Key, Model: b.Model, spoolToken: b.Token}
	switch strings.ToLower(strings.Join(strings.Fields(b.Model), " ")) {
	case "zdesigner gk888t", "zebra gk888t", "zdesigner gk888t (zpl)", "zdesigner 105sl 300dpi":
		d.Profile = spoolProfile(printer.FormatZPL)
	case "zdesigner gk888t (epl)":
		d.Profile = spoolProfile(printer.FormatEPL)
	case "epson tm-t82", "epson tm-t82 receipt":
		d.Profile = spoolProfile(printer.FormatESCPOS)
	}
	return d
}
