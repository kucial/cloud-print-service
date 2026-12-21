package main

import (
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func TestWindowsBackendPrinterLayout(t *testing.T) {
	var p printerInfo2
	ptr := unsafe.Sizeof(uintptr(0))
	if unsafe.Offsetof(p.driver) != 4*ptr || unsafe.Offsetof(p.attributes) != 13*ptr || unsafe.Sizeof(p) != 13*ptr+32 {
		t.Fatal("PRINTER_INFO_2W layout mismatch")
	}
}

func TestWindowsQueueFailures(t *testing.T) {
	if err := checkQueueSize(1, 0, windows.ERROR_ACCESS_DENIED); !errors.Is(err, errQueueMissing) {
		t.Fatalf("empty enumeration used stale last error: %v", err)
	}
	if err := checkQueueSize(0, 128, windows.ERROR_INSUFFICIENT_BUFFER); err != nil {
		t.Fatalf("normal sizing call: %v", err)
	}
	if err := checkQueueSize(0, 128, windows.ERROR_ACCESS_DENIED); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("ignored failure: %v", err)
	}
	for _, size := range []uint32{0, 17 << 20} {
		if err := checkQueueSize(0, size, windows.ERROR_INSUFFICIENT_BUFFER); err == nil {
			t.Fatalf("accepted buffer size %d", size)
		}
	}
	for cause, retry := range map[error]bool{errQueueMissing: false, windows.ERROR_INVALID_DATATYPE: false,
		windows.ERROR_INVALID_PRINTER_NAME: false, windows.ERROR_SERVICE_NOT_ACTIVE: true, windows.ERROR_BUSY: true} {
		result := queueFailure(fmt.Errorf("queue: %w", cause))
		if !result.Rejected || result.Retryable != retry || result.JobID != 0 || result.Bytes != 0 {
			t.Fatalf("invalid result for %v: %+v", cause, result)
		}
	}
}

type fakeService struct {
	cfg                         mgr.Config
	state                       svc.State
	failUpdate, failStart, hang bool
	stops, starts               int
}

func (s *fakeService) Config() (mgr.Config, error) { return s.cfg, nil }
func (s *fakeService) UpdateConfig(cfg mgr.Config) error {
	s.cfg = cfg // even a failed update can have partially applied
	if s.failUpdate && cfg.BinaryPathName == "new" {
		return windows.ERROR_ACCESS_DENIED
	}
	return nil
}
func (s *fakeService) Query() (svc.Status, error) { return svc.Status{State: s.state}, nil }
func (s *fakeService) Control(cmd svc.Cmd) (svc.Status, error) {
	s.stops++
	s.state = svc.StopPending
	if !s.hang {
		s.state = svc.Stopped
	}
	return s.Query()
}
func (s *fakeService) Start(...string) error {
	s.starts++
	if s.failStart && s.cfg.BinaryPathName == "new" {
		return windows.ERROR_FILE_NOT_FOUND
	}
	s.state = svc.Running
	return nil
}

func TestWindowsServiceUpgrade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			mode                  string
			wantStarts, wantStops int
		}{
			{"update fails", 0, 0}, {"stop times out", 0, 1}, {"start fails", 2, 1}, {"success", 1, 1},
		} {
			s := &fakeService{cfg: mgr.Config{BinaryPathName: "old"}, state: svc.Running,
				failUpdate: tc.mode == "update fails", failStart: tc.mode == "start fails", hang: tc.mode == "stop times out"}
			err := updateService(s, "new")
			if (err == nil) != (tc.mode == "success") || s.starts != tc.wantStarts || s.stops != tc.wantStops {
				t.Fatalf("%s: %+v, %v", tc.mode, s, err)
			}
			if err != nil && s.cfg.BinaryPathName != "old" {
				t.Fatalf("%s: configuration not restored", tc.mode)
			}
			if !s.hang && s.state != svc.Running {
				t.Fatalf("%s: service left stopped", tc.mode)
			}
		}
	})
}

func TestWindowsServiceRemoval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if err := waitForServiceRemoval(func() error { return windows.ERROR_ACCESS_DENIED }); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Fatal(err)
		}
		if err := waitForServiceRemoval(func() error { return windows.ERROR_SERVICE_MARKED_FOR_DELETE }); err == nil {
			t.Fatal("pending delete reported success")
		}
		checks := 0
		err := waitForServiceRemoval(func() error {
			checks++
			if checks < 3 {
				return nil
			}
			return windows.ERROR_SERVICE_DOES_NOT_EXIST
		})
		if err != nil || checks != 3 {
			t.Fatalf("checks=%d err=%v", checks, err)
		}
	})
}
