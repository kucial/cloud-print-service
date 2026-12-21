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

func TestInteractiveSetupSelectsDisplayedPrinterAndKeepsQueueMetadata(t *testing.T) {
	input := strings.NewReader("\n\n\n\n2\nzpl\ntoken\n")
	var output bytes.Buffer
	cfg := Config{ServerURL: "http://server:8080", Site: "wh1", AgentID: "pc1", WindowsBackend: "spooler"}
	cfg, token, err := interactiveSetup(cfg, input, &output, []setupQueueChoice{
		{Display: "Zebra GK888t", Queue: "ZDesigner GK888t"},
		{Display: "Epson TM-T82", Queue: "Epson TM-T82"},
	}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if token != "token" || len(cfg.WindowsQueues) != 1 || cfg.WindowsQueues[0].Name != "Epson TM-T82" || cfg.WindowsQueues[0].Format != "zpl" {
		t.Fatalf("setup = %+v token=%q", cfg, token)
	}
	if !strings.Contains(output.String(), "Zebra GK888t") {
		t.Fatalf("output did not identify the physical printer: %s", output.String())
	}
}

func TestInteractiveSetupDirectUSBDisplaysUSBPrinters(t *testing.T) {
	input := strings.NewReader("\n\n\ndirect_usb\ntoken\n")
	var output bytes.Buffer
	cfg, token, err := interactiveSetup(Config{ServerURL: "http://server:8080", Site: "wh1", AgentID: "pc1"}, input, &output,
		nil, []setupQueueChoice{{Display: "Zebra GK888t"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if token != "token" || cfg.WindowsBackend != "direct_usb" || len(cfg.WindowsQueues) != 0 {
		t.Fatalf("setup = %+v token=%q", cfg, token)
	}
	if !strings.Contains(output.String(), "Discovered USB printers") || !strings.Contains(output.String(), "Zebra GK888t") {
		t.Fatalf("USB discovery missing from output: %s", output.String())
	}
}

func TestInteractiveSetupUsesDiscoveredQueuesOverSampleNames(t *testing.T) {
	input := strings.NewReader("\n\n\n\n\nzpl+epl\ntoken\n")
	var output bytes.Buffer
	cfg := Config{
		ServerURL: "http://server:8080", Site: "wh1", AgentID: "pc1", WindowsBackend: "spooler",
		WindowsQueues: []windowsQueue{{Name: "ZDesigner GK888t", Format: "zpl+epl"}},
	}
	cfg, _, err := interactiveSetup(cfg, input, &output, []setupQueueChoice{{Display: "Actual Zebra", Queue: "Actual Zebra Queue"}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.WindowsQueues) != 1 || cfg.WindowsQueues[0].Name != "Actual Zebra Queue" {
		t.Fatalf("queues = %+v", cfg.WindowsQueues)
	}
}
