package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestParsePrinterSelection(t *testing.T) {
	got, err := parsePrinterSelection("2,1,2", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != 1 || got[1] != 0 {
		t.Fatalf("selection = %#v", got)
	}
	got, err = parsePrinterSelection("all", 2)
	if err != nil || len(got) != 2 {
		t.Fatalf("all selection = %#v, %v", got, err)
	}
}

func TestConfiguredPrinterMatchesPhysicalSelectors(t *testing.T) {
	if !configuredPrinter([]string{"GK888t"}, "GK888t", "pc-usb1", "usb1") {
		t.Fatal("model selector did not match")
	}
	if !configuredPrinter([]string{"usb1"}, "Zebra GK888t", "pc-usb1", "usb1") {
		t.Fatal("physical selector did not match")
	}
	if configuredPrinter([]string{"other"}, "GK888t", "pc-usb1", "usb1") {
		t.Fatal("unrelated selector matched")
	}
}

func TestSetupPrinterChoicesUseIEEE1284ModelAndUSBKey(t *testing.T) {
	choices := interactivePrinterChoices(usbInventory([]usbDevice{
		{Key: "serial-42", ID1284: "MFG:Zebra;MDL:GK888t;"},
		{Key: "lp0"},
	}, false))
	if len(choices) != 2 || choices[0].Display != "GK888t" || choices[0].Selector != "serial-42" {
		t.Fatalf("IEEE-1284 choice = %+v", choices)
	}
	if choices[1].Display != "lp0" || choices[1].Selector != "lp0" {
		t.Fatalf("fallback choice = %+v", choices[1])
	}
}

func TestInteractiveSetupSelectsDisplayedPrinter(t *testing.T) {
	input := strings.NewReader("\n\n\n\n1\ntoken\nresponsive\n")
	var output bytes.Buffer
	cfg := Config{ServerURL: "http://server:8080", Site: "wh1", AgentID: "pc1", WindowsBackend: "spooler"}
	cfg, token, err := interactiveSetup(cfg, input, &output, fakeDiscovery(
		discoveredPrinter{Model: "Zebra GK888t", Key: "usb-zebra"},
		discoveredPrinter{Model: "Epson TM-T82", Key: "usb-epson"},
	), "", "windows")
	if err != nil {
		t.Fatal(err)
	}
	if token != "token" || cfg.QueuePolling != pollResponsive || len(cfg.Printers) != 1 || cfg.Printers[0] != "usb-epson" {
		t.Fatalf("setup = %+v token=%q", cfg, token)
	}
	if !strings.Contains(output.String(), "Zebra GK888t") {
		t.Fatalf("output did not identify the physical printer: %s", output.String())
	}
}

func TestInteractiveSetupDirectUSBDisplaysUSBPrinters(t *testing.T) {
	input := strings.NewReader("\n\n\ndirect_usb\n\ntoken\n")
	var output bytes.Buffer
	cfg, token, err := interactiveSetup(Config{ServerURL: "http://server:8080", Site: "wh1", AgentID: "pc1"}, input, &output,
		fakeDiscovery(discoveredPrinter{Model: "Zebra GK888t", Key: "usb-zebra"}), "", "windows")
	if err != nil {
		t.Fatal(err)
	}
	if token != "token" || cfg.WindowsBackend != "direct_usb" || len(cfg.Printers) != 1 {
		t.Fatalf("setup = %+v token=%q", cfg, token)
	}
	if !strings.Contains(output.String(), "Zebra GK888t") {
		t.Fatalf("USB discovery missing from output: %s", output.String())
	}
}

func TestInteractiveSetupUsesDiscoveredPrinters(t *testing.T) {
	input := strings.NewReader("\n\n\n\n\n token\n")
	var output bytes.Buffer
	cfg := Config{
		ServerURL: "http://server:8080", Site: "wh1", AgentID: "pc1", WindowsBackend: "spooler",
	}
	cfg, _, err := interactiveSetup(cfg, input, &output, fakeDiscovery(discoveredPrinter{Model: "Actual Zebra", Key: "usb-zebra"}), "", "windows")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Printers) != 1 || cfg.Printers[0] != "usb-zebra" {
		t.Fatalf("printers = %+v", cfg.Printers)
	}
}

func TestInteractiveSetupLinuxSkipsWindowsBackend(t *testing.T) {
	input := strings.NewReader("\n\n\n1\ntoken\n")
	var output bytes.Buffer
	cfg := Config{ServerURL: "http://server:8080", Site: "wh1", AgentID: "pc1", WindowsBackend: "spooler"}
	cfg, token, err := interactiveSetup(cfg, input, &output, fakeDiscovery(
		discoveredPrinter{Model: "Zebra GK888t", Key: "usb-zebra"},
		discoveredPrinter{Model: "Epson TM-T82", Key: "usb-epson"},
	), "", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if token != "token" || cfg.WindowsBackend != "" || len(cfg.Printers) != 1 || cfg.Printers[0] != "usb-epson" {
		t.Fatalf("setup = %+v token=%q", cfg, token)
	}
	if !strings.Contains(output.String(), "platform-native printer discovery") {
		t.Fatalf("output did not identify the platform backend: %s", output.String())
	}
}

func TestInteractiveSetupWithoutPrintersContinues(t *testing.T) {
	input := strings.NewReader("\n\n\ntoken\n")
	var output bytes.Buffer
	cfg, token, err := interactiveSetup(Config{ServerURL: "http://server:8080", Site: "wh1", AgentID: "pc1"}, input, &output, fakeDiscovery(), "", "darwin")
	if err != nil {
		t.Fatal(err)
	}
	if token != "token" || cfg.Printers != nil || cfg.QueuePolling != pollBalanced {
		t.Fatalf("setup = %+v token=%q", cfg, token)
	}
	if !strings.Contains(output.String(), "No USB printers discovered") {
		t.Fatalf("missing empty discovery message: %s", output.String())
	}
}

func fakeDiscovery(devices ...discoveredPrinter) discoveryFunc {
	return func(context.Context, Config, map[string]*usbPrinter) ([]discoveredPrinter, error) {
		return devices, nil
	}
}
