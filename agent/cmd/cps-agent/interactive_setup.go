package main

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/kucial/cloud-print-service/pkg/printer"
)

type setupQueueChoice struct {
	Display string
	Queue   string
}

// interactiveSetup collects the settings that are easy to get wrong in a Windows
// installation. Discovery is supplied by the caller so the prompt logic remains
// testable on every platform.
func interactiveSetup(cfg Config, in io.Reader, out io.Writer, discoveredQueues, discoveredUSB []setupQueueChoice, suppliedToken string) (Config, string, error) {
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

	backend := strings.ToLower(strings.TrimSpace(cfg.WindowsBackend))
	if backend == "" {
		backend = "spooler"
	}
	if backend, err = promptChoice(r, out, "Backend", backend, []string{"spooler", "direct_usb"}); err != nil {
		return cfg, "", err
	}
	cfg.WindowsBackend = backend
	if backend == "direct_usb" {
		cfg.WindowsQueues = nil
		if len(discoveredUSB) > 0 {
			fmt.Fprintln(out, "Discovered USB printers:")
			for _, choice := range discoveredUSB {
				fmt.Fprintf(out, "  - %s\n", choice.Display)
			}
		}
		token, err := setupToken(r, out, cfg, suppliedToken)
		return cfg, token, err
	}

	choices := make([]setupQueueChoice, 0, len(cfg.WindowsQueues))
	if len(discoveredQueues) > 0 {
		for _, choice := range discoveredQueues {
			if choice.Queue = strings.TrimSpace(choice.Queue); choice.Queue != "" {
				if choice.Display = strings.TrimSpace(choice.Display); choice.Display == "" {
					choice.Display = choice.Queue
				}
				choices = append(choices, choice)
			}
		}
	} else if len(cfg.WindowsQueues) > 0 {
		for _, q := range cfg.WindowsQueues {
			if name := strings.TrimSpace(q.Name); name != "" {
				choices = append(choices, setupQueueChoice{Display: name, Queue: name})
			}
		}
	} else {
		for _, choice := range discoveredQueues {
			if choice.Queue = strings.TrimSpace(choice.Queue); choice.Queue != "" {
				if choice.Display = strings.TrimSpace(choice.Display); choice.Display == "" {
					choice.Display = choice.Queue
				}
				choices = append(choices, choice)
			}
		}
	}
	if len(choices) == 0 {
		return cfg, "", fmt.Errorf("no Windows print queues were discovered")
	}
	fmt.Fprintln(out, "Discovered printers:")
	for i, choice := range choices {
		if choice.Display == choice.Queue {
			fmt.Fprintf(out, "  %d. %s\n", i+1, choice.Display)
		} else {
			fmt.Fprintf(out, "  %d. %s (Windows queue: %s)\n", i+1, choice.Display, choice.Queue)
		}
	}
	selection, err := promptValue(r, out, "Printer numbers (comma-separated, default all)", "")
	if err != nil {
		return cfg, "", err
	}
	indexes, err := parseQueueSelection(selection, len(choices))
	if err != nil {
		return cfg, "", err
	}
	existing := make(map[string]windowsQueue, len(cfg.WindowsQueues))
	for _, q := range cfg.WindowsQueues {
		existing[strings.ToLower(strings.TrimSpace(q.Name))] = q
	}
	cfg.WindowsQueues = make([]windowsQueue, 0, len(indexes))
	for _, index := range indexes {
		q := existing[strings.ToLower(choices[index].Queue)]
		if q.Name == "" {
			q = windowsQueue{Name: choices[index].Queue, Format: dualLabel}
			format, promptErr := promptChoice(r, out, "Native format for "+choices[index].Display, string(q.Format), setupFormats)
			if promptErr != nil {
				return cfg, "", promptErr
			}
			q.Format = printer.Format(format)
		}
		q.Name = choices[index].Queue
		if q.Format == "" {
			q.Format = dualLabel
		}
		cfg.WindowsQueues = append(cfg.WindowsQueues, q)
	}
	token, err := setupToken(r, out, cfg, suppliedToken)
	return cfg, token, err
}

var setupFormats = []string{
	string(printer.FormatZPL), string(printer.FormatEPL), string(dualLabel),
	string(printer.FormatESCPOS), string(printer.FormatPCL), string(printer.FormatPostScript), string(printer.FormatPDF),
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

func parseQueueSelection(value string, count int) ([]int, error) {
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
			return nil, fmt.Errorf("queue selection %q is invalid, choose numbers from 1 to %d", value, count)
		}
		if !seen[n-1] {
			seen[n-1] = true
			indexes = append(indexes, n-1)
		}
	}
	if len(indexes) == 0 {
		return nil, fmt.Errorf("select at least one Windows print queue")
	}
	return indexes, nil
}
