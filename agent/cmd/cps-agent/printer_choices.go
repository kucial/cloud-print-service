package main

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"sort"
	"strings"

	"github.com/kucial/cloud-print-service/pkg/printer"
)

// Both providers describe a physical printer. Only the selected provider can
// populate its private route. The UI and server never receive that route.
type discoveredPrinter struct {
	Key, Model string
	Profile    printer.Profile
	usb        usbDevice
	spoolToken string
}

type discoveryFunc func(context.Context, Config, map[string]*usbPrinter) ([]discoveredPrinter, error)

func discoverPrinters(ctx context.Context, cfg Config, skip map[string]*usbPrinter) ([]discoveredPrinter, error) {
	if runtime.GOOS == "windows" {
		return discoverWindows(ctx, cfg, skip, listSpoolPrinters, listWindowsDirect)
	}
	devices, err := listUSB()
	return usbInventory(devices, false), err
}

func discoverWindows(ctx context.Context, cfg Config, skip map[string]*usbPrinter,
	spool func(context.Context) ([]discoveredPrinter, error),
	direct func(map[string]*usbPrinter) ([]usbDevice, error)) ([]discoveredPrinter, error) {
	if err := cfg.validateBackend("windows"); err != nil {
		return nil, err
	}
	if cfg.WindowsBackend == "spooler" {
		return spool(ctx)
	}
	devices, err := direct(skip)
	return usbInventory(devices, true), err
}

func usbInventory(devices []usbDevice, strict bool) []discoveredPrinter {
	counts := map[string]int{}
	if strict {
		for _, d := range devices {
			counts[strings.ToLower(usbKey(d.Key))]++
		}
	}
	var out []discoveredPrinter
	for _, d := range devices {
		if strings.TrimSpace(d.Key) == "" {
			continue
		}
		key := usbKey(d.Key)
		profile := printer.ParseDeviceID(d.ID1284).Profile()
		if strict && (profile.Driver == "" || blockedUSB.MatchString(d.Path) || counts[strings.ToLower(key)] != 1) {
			continue
		}
		model := model1284(d.ID1284)
		if model == "" {
			model = key
		}
		out = append(out, discoveredPrinter{Key: key, Model: model, Profile: profile, usb: d})
	}
	return out
}

func interactivePrinterChoices(devices []discoveredPrinter) []setupPrinterChoice {
	counts := map[string]int{}
	for _, d := range devices {
		counts[strings.ToLower(d.Model)]++
	}
	choices := make([]setupPrinterChoice, 0, len(devices))
	for _, d := range devices {
		display := d.Model
		if counts[strings.ToLower(display)] > 1 {
			display += " (" + d.Key + ")"
		}
		choices = append(choices, setupPrinterChoice{Display: display, Selector: d.Key, Model: d.Model, NeedsFormat: d.spoolToken != "" && d.Profile.Driver == ""})
	}
	sort.SliceStable(choices, func(i, j int) bool { return choices[i].Display < choices[j].Display })
	return choices
}

// Windows uses the same inventory for initial setup, startup and rescans.
// A live USB path is retained without opening or probing it again.
func windowsBackends(ctx context.Context, cfg Config, log *slog.Logger, live map[string]*usbPrinter, discover discoveryFunc) ([]Backend, error) {
	if err := cfg.validateBackend("windows"); err != nil {
		return nil, err
	}
	inventory, err := discover(ctx, cfg, live)
	if err != nil {
		return nil, err
	}
	var out []Backend
	var devices []usbDevice
	for _, d := range inventory {
		if (cfg.WindowsBackend == "spooler") != (d.spoolToken != "") {
			return nil, fmt.Errorf("unexpected printer route for %s", cfg.WindowsBackend)
		}
		if len(cfg.Printers) > 0 && !configuredPrinter(cfg.Printers, d.Model, cfg.AgentID+"-"+d.Key, d.Key) {
			continue
		}
		if d.spoolToken != "" {
			if d.Profile.Driver == "" {
				f := cfg.PrinterFormats[d.Key]
				if f == "" {
					log.Warn("select a RAW language in setup before connecting this printer", "model", d.Model, "key", d.Key)
					continue
				}
				d.Profile = spoolProfile(printer.Format(f))
			}
			out = append(out, newSpoolBackend(cfg, d))
		} else if u := live[d.usb.Path]; u != nil {
			out = append(out, u)
		} else {
			devices = append(devices, d.usb)
		}
	}
	if len(devices) > 0 {
		out = append(out, identifyUSBBackends(ctx, log, devices, nil)...)
	}
	return out, nil
}

func (c *Config) setPrinterFormat(key, value string) error {
	value = strings.ToLower(strings.TrimSpace(value))
	if spoolProfile(printer.Format(value)).Driver == "" {
		return fmt.Errorf("unsupported RAW format %q for printer %s", value, key)
	}
	if c.PrinterFormats == nil {
		c.PrinterFormats = make(map[string]string)
	}
	c.PrinterFormats[key] = value
	return nil
}
