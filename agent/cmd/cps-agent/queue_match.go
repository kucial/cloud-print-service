package main

import (
	"strings"
	"unicode"
)

// matchQueueNames keeps spooler queues whose names identify one of the
// discovered physical printers. Generic driver words are ignored so a queue
// named "ZDesigner GK888t" matches a device model such as "GK888t (EPL)".
func matchQueueNames(queues, models []string) []string {
	if len(queues) <= 1 {
		return append([]string(nil), queues...)
	}
	var out []string
	for _, queue := range queues {
		for _, model := range models {
			if queueMatchesModel(queue, model) {
				out = append(out, queue)
				break
			}
		}
	}
	return out
}

func queueMatchesModel(queue, model string) bool {
	q := queueTokens(queue)
	for token := range queueTokens(model) {
		if q[token] {
			return true
		}
	}
	return false
}

func queueTokens(s string) map[string]bool {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	ignore := map[string]bool{
		"zebra": true, "zdesigner": true, "ztc": true, "printer": true,
		"epl": true, "zpl": true, "dpi": true, "series": true, "usb": true,
	}
	out := map[string]bool{}
	for _, token := range strings.Fields(b.String()) {
		if !ignore[token] && len(token) >= 3 {
			out[token] = true
		}
	}
	return out
}
