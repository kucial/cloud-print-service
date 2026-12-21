package main

import (
	"regexp"
	"strings"
)

// PL-2305 bridges can stall after GET_DEVICE_ID. Exclude before CreateFile,
// including rescan and any attempted reopen of a previously served device.
var blockedUSB = regexp.MustCompile(`(?i)^.*#vid_067b&pid_2305[&#]`)

func instanceKey(path string) string {
	parts := strings.Split(path, "#")
	if len(parts) >= 3 {
		return parts[2]
	}
	return path
}

func usbInstanceID(path string) string {
	parts := strings.Split(path, "#")
	if len(parts) != 4 || !strings.EqualFold(parts[0], `\\?\usb`) || parts[1] == "" || parts[2] == "" {
		return ""
	}
	return `USB\` + parts[1] + `\` + parts[2]
}
