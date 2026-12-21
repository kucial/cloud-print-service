//go:build !windows

package main

import (
	"context"
	"errors"
)

func listSpoolPrinters(context.Context) ([]discoveredPrinter, error) {
	return nil, errors.New("Windows spooler unavailable")
}

func listWindowsDirect(map[string]*usbPrinter) ([]usbDevice, error) {
	return nil, errors.New("Windows direct USB unavailable")
}
