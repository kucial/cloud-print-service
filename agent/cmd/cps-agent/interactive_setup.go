package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
)

type setupPrinterChoice struct {
	Display     string
	Selector    string
	Model       string
	NeedsFormat bool
}

// interactiveSetup collects the settings that are easy to get wrong during an
// installation. Discovery is supplied by the caller so the prompt logic remains
// testable on every platform.
func interactiveSetup(cfg Config, in io.Reader, out io.Writer, discover discoveryFunc, suppliedToken, platform string) (Config, string, error) {
	cfg.PrinterFormats = maps.Clone(cfg.PrinterFormats)
	r := bufio.NewReader(in)
	var err error
	if cfg.ServerURL, err = promptValue(r, out, "Server address", cfg.ServerURL); err != nil {
		return cfg, "", err
	}
	if cfg.Site, err = promptValue(r, out, "Site", cfg.Site); err != nil {
		return cfg, "", err
	}
	if cfg.AgentID, err = promptValue(r, out, "Agent ID", cfg.AgentID); err != nil {
		return cfg, "", err
	}

	if platform == "windows" {
		backend := strings.ToLower(strings.TrimSpace(cfg.WindowsBackend))
		if backend == "" {
			backend = "spooler"
		}
		if backend, err = promptChoice(r, out, "Backend", backend, []string{"spooler", "direct_usb"}); err != nil {
			return cfg, "", err
		}
		cfg.WindowsBackend = backend
	} else {
		fmt.Fprintln(out, "Backend: platform-native printer discovery")
		cfg.WindowsBackend = ""
	}
	devices, err := discover(context.Background(), cfg, nil)
	if err != nil {
		return cfg, "", err
	}
	if err := selectPrinters(r, out, &cfg, interactivePrinterChoices(devices)); err != nil {
		return cfg, "", err
	}
	token, err := setupToken(r, out, cfg, suppliedToken)
	if err != nil {
		return cfg, "", err
	}
	if cfg.QueuePolling == "" {
		cfg.QueuePolling = pollBalanced
	}
	fmt.Fprintln(out, "Queue polling: 100 ms while active. Idle limit: balanced 1 s, responsive 500 ms.")
	mode, err := promptChoice(r, out, "Queue polling", cfg.QueuePolling, []string{pollBalanced, pollResponsive})
	if err == io.EOF {
		// Older scripted setups end after the original prompts.
		return cfg, token, nil
	}
	if err == nil {
		cfg.QueuePolling = mode
	}
	return cfg, token, err
}

func (c setupPrinterChoice) selected(cfg Config) bool {
	return len(cfg.Printers) == 0 || configuredPrinter(cfg.Printers, c.Model, cfg.AgentID+"-"+c.Selector, c.Selector)
}

func emptyPrinterHint(backend string) string {
	switch backend {
	case "direct_usb":
		return "No supported USB printers found. Selection kept. Use spooler for PL-2305 adapters."
	case "spooler":
		return "No uniquely matched USB printers found. Selection kept. Check Windows printer installation."
	default:
		return "No USB printers discovered. Keeping existing selection."
	}
}

func selectPrinters(r *bufio.Reader, out io.Writer, cfg *Config, choices []setupPrinterChoice) error {
	if len(choices) == 0 {
		fmt.Fprintln(out, emptyPrinterHint(cfg.WindowsBackend))
		if len(cfg.Printers) == 0 {
			fmt.Fprintln(out, "An empty selection allows all supported printers.")
		}
		return nil
	}
	fmt.Fprintln(out, "Discovered printers:")
	for i, c := range choices {
		marker := " "
		if c.selected(*cfg) {
			marker = "*"
		}
		fmt.Fprintf(out, "  %s %d. %s\n", marker, i+1, c.Display)
	}
	label := "Printer numbers (comma-separated, default all)"
	if len(cfg.Printers) > 0 {
		label = "Printer numbers (comma-separated, Enter keeps saved selection including offline printers)"
	}
	selection, err := promptValue(r, out, label, "")
	if err != nil {
		return err
	}
	if selection != "" || len(cfg.Printers) == 0 {
		indexes, err := parsePrinterSelection(selection, len(choices))
		if err != nil {
			return err
		}
		cfg.Printers = nil
		for _, i := range indexes {
			cfg.Printers = append(cfg.Printers, choices[i].Selector)
		}
	}
	for _, c := range choices {
		if !c.NeedsFormat || !c.selected(*cfg) {
			continue
		}
		formats := []string{"skip"}
		for _, f := range rawFormats {
			formats = append(formats, string(f))
		}
		def := cfg.PrinterFormats[c.Selector]
		if def == "" {
			def = "skip"
		}
		value, err := promptChoice(r, out, "RAW language for "+c.Display, def, formats)
		if err != nil {
			return err
		}
		if value == "skip" {
			delete(cfg.PrinterFormats, c.Selector)
			fmt.Fprintln(out, "Printer will remain unavailable until a RAW language is selected.")
			continue
		}
		if err := cfg.setPrinterFormat(c.Selector, value); err != nil {
			return err
		}
	}
	return nil
}

func setupToken(r *bufio.Reader, out io.Writer, cfg Config, supplied string) (string, error) {
	supplied = strings.TrimSpace(supplied)
	if supplied != "" || cfg.Token != "" {
		return supplied, nil
	}
	token, err := promptValue(r, out, "Enrollment token", "")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("enrollment token is required for a new setup")
	}
	return strings.TrimSpace(token), nil
}

func promptValue(r *bufio.Reader, out io.Writer, label, defaultValue string) (string, error) {
	if defaultValue != "" {
		fmt.Fprintf(out, "%s [%s]: ", label, defaultValue)
	} else {
		fmt.Fprintf(out, "%s: ", label)
	}
	line, err := r.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return defaultValue, nil
	}
	return line, nil
}

func promptChoice(r *bufio.Reader, out io.Writer, label, defaultValue string, choices []string) (string, error) {
	fmt.Fprintf(out, "%s (%s) [%s]: ", label, strings.Join(choices, "/"), defaultValue)
	line, err := r.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	line = strings.ToLower(strings.TrimSpace(line))
	if line == "" {
		return defaultValue, nil
	}
	for _, choice := range choices {
		if line == choice {
			return line, nil
		}
	}
	return "", fmt.Errorf("choose one of %s", strings.Join(choices, ", "))
}

func parsePrinterSelection(value string, count int) ([]int, error) {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "all") {
		indexes := make([]int, count)
		for i := range indexes {
			indexes[i] = i
		}
		return indexes, nil
	}
	seen := make(map[int]bool)
	var indexes []int
	for _, part := range strings.Split(value, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 || n > count {
			return nil, fmt.Errorf("printer selection %q is invalid, choose numbers from 1 to %d", value, count)
		}
		if !seen[n-1] {
			seen[n-1] = true
			indexes = append(indexes, n-1)
		}
	}
	if len(indexes) == 0 {
		return nil, fmt.Errorf("select at least one printer")
	}
	return indexes, nil
}
