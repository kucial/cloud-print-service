package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestParseQueueSelection(t *testing.T) {
	got, err := parseQueueSelection("2,1,2", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != 1 || got[1] != 0 {
		t.Fatalf("selection = %#v", got)
	}
	got, err = parseQueueSelection("all", 2)
	if err != nil || len(got) != 2 {
		t.Fatalf("all selection = %#v, %v", got, err)
	}
}

func TestConfiguredPrinterMatchesPhysicalAndSpoolerSelectors(t *testing.T) {
	if !configuredPrinter([]string{"ZDesigner GK888t"}, "winspool/ZDesigner GK888t", "pc-usb1", "usb1") {
		t.Fatal("spooler route selector did not match")
	}
	if !configuredPrinter([]string{"usb1"}, "usb/usb1", "pc-usb1", "usb1") {
		t.Fatal("physical selector did not match")
	}
	if configuredPrinter([]string{"other"}, "winspool/ZDesigner GK888t", "pc-usb1", "usb1") {
		t.Fatal("unrelated selector matched")
	}
}

func TestInteractiveSetupSelectsDisplayedPrinter(t *testing.T) {
	input := strings.NewReader("\n\n\n\n2\ntoken\n")
	var output bytes.Buffer
	cfg := Config{ServerURL: "http://server:8080", Site: "wh1", AgentID: "pc1", WindowsBackend: "spooler"}
	cfg, token, err := interactiveSetup(cfg, input, &output, []setupQueueChoice{
		{Display: "Zebra GK888t", Queue: "ZDesigner GK888t"},
		{Display: "Epson TM-T82", Queue: "Epson TM-T82"},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if token != "token" || len(cfg.Printers) != 1 || cfg.Printers[0] != "Epson TM-T82" {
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
		nil, []setupQueueChoice{{Display: "Zebra GK888t"}}, "")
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
	cfg, _, err := interactiveSetup(cfg, input, &output, []setupQueueChoice{{Display: "Actual Zebra", Queue: "Actual Zebra Queue"}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Printers) != 1 || cfg.Printers[0] != "Actual Zebra Queue" {
		t.Fatalf("printers = %+v", cfg.Printers)
	}
}
