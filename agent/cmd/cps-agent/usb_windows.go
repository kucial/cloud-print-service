//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modCfgMgr32                       = windows.NewLazySystemDLL("cfgmgr32.dll")
	procCMGetDeviceInterfaceListSizeW = modCfgMgr32.NewProc("CM_Get_Device_Interface_List_SizeW")
	procCMGetDeviceInterfaceListW     = modCfgMgr32.NewProc("CM_Get_Device_Interface_ListW")
)

// listDeviceInterfaces calls CM_Get_Device_Interface_ListW with a NULL pDeviceID.
// golang.org/x/sys/windows.CM_Get_Device_Interface_List("") passes a non-NULL pointer
// to L"", which Windows 10+ accepts but Windows 7 rejects with CR_INVALID_DATA (0x13).
func listDeviceInterfaces(classGUID *windows.GUID, flags uint32) ([]string, error) {
	const (
		crSuccess     = 0x00000000
		crBufferSmall = 0x0000001A
	)
	var buf []uint16
	for {
		var buflen uint32
		r, _, _ := procCMGetDeviceInterfaceListSizeW.Call(
			uintptr(unsafe.Pointer(&buflen)),
			uintptr(unsafe.Pointer(classGUID)),
			0, // NULL pDeviceID — required on Windows 7
			uintptr(flags),
		)
		if r != crSuccess {
			return nil, fmt.Errorf("CM_Get_Device_Interface_List_SizeW: CfgMgr error 0x%08x", r)
		}
		if buflen <= 1 {
			return nil, nil
		}
		buf = make([]uint16, buflen)
		r, _, _ = procCMGetDeviceInterfaceListW.Call(
			uintptr(unsafe.Pointer(classGUID)),
			0, // NULL pDeviceID
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(buflen),
			uintptr(flags),
		)
		if r == crSuccess {
			break
		}
		if r != crBufferSmall {
			return nil, fmt.Errorf("CM_Get_Device_Interface_ListW: CfgMgr error 0x%08x", r)
		}
	}
	var out []string
	for i := 0; i < len(buf); {
		j := i
		for j < len(buf) && buf[j] != 0 {
			j++
		}
		if j == i {
			break
		}
		out = append(out, windows.UTF16ToString(buf[i:j]))
		i = j + 1
	}
	return out, nil
}

// GUID_DEVINTERFACE_USBPRINT: every printer bound to usbprint.sys — which is every USB
// printer with a normal vendor driver installed — exposes this device interface.
var guidUSBPrint = windows.GUID{
	Data1: 0x28d78fad, Data2: 0x5a12, Data3: 0x11d1,
	Data4: [8]byte{0xae, 0x5b, 0x00, 0x00, 0xf8, 0x03, 0xa8, 0xc2},
}

// IOCTL_USBPRINT_GET_1284_ID = CTL_CODE(FILE_DEVICE_UNKNOWN, 13, METHOD_BUFFERED, FILE_ANY_ACCESS)
const ioctlUSBPrintGet1284ID = 0x220034

func listUSBPrinters() ([]usbDevice, error) {
	return listUSBPrintersFiltered(nil)
}

func listUSBPrintersFiltered(skipPaths map[string]bool) ([]usbDevice, error) {
	return windowsDirectInventory(skipPaths, nil)
}

// Direct mode uses the current interface list as its presence snapshot.
// Reuse known metadata for live paths without reopening a printing device.
func listWindowsDirect(live map[string]*usbPrinter) ([]usbDevice, error) {
	return windowsDirectInventory(nil, live)
}

func windowsDirectInventory(skip map[string]bool, live map[string]*usbPrinter) ([]usbDevice, error) {
	paths, err := listDeviceInterfaces(&guidUSBPrint, windows.CM_GET_DEVICE_INTERFACE_LIST_PRESENT)
	if err != nil {
		return nil, err
	}
	return identifiedUSBDevices(paths, skip, func(path string) (usbDevice, error) {
		if u := live[path]; u != nil {
			return u.dev, nil
		}
		return identifyWindowsUSB(path)
	}), nil
}

func identifyWindowsUSB(path string) (usbDevice, error) {
	port, err := openUSBPort(path)
	if err != nil {
		return usbDevice{}, err
	}
	defer port.Close()
	return usbDevice{Path: path, Key: instanceKey(path), ID1284: port.(*winPort).deviceID()}, nil
}

type winPort struct {
	h        windows.Handle
	path     string
	ctx      context.Context
	detached bool
}

func (w *winPort) setContext(ctx context.Context) { w.ctx = ctx }

func openUSBPort(path string) (usbPort, error) {
	if blockedUSB.MatchString(path) {
		return nil, errors.New("PL-2305 requires Windows spooler")
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	key := strings.ToLower(path)
	if _, busy := activePorts.LoadOrStore(key, time.Time{}); busy {
		return nil, errUSBPending
	}
	h, err := windows.CreateFile(name,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		activePorts.Delete(key)
		return nil, err
	}
	return &winPort{h: h, path: key, ctx: context.Background()}, nil
}

func (w *winPort) Write(p []byte, timeout time.Duration) (int, error) {
	total := 0
	deadline := time.Now().Add(timeout)
	for total < len(p) {
		left := time.Until(deadline)
		if left <= 0 {
			return total, errUSBTimeout
		}
		n, err := w.io(usbWrite, p[total:], left)
		if n == 0 && err == nil {
			return total, io.ErrShortWrite
		}
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (w *winPort) Read(p []byte, timeout time.Duration) (int, error) {
	return w.io(usbRead, p, timeout)
}

type usbOp int

const (
	usbRead usbOp = iota
	usbWrite
	usbID
)

// io uses private, pinned storage: a timed-out caller can immediately reuse p,
// while Windows may still be reading or writing the request in the background.
func (w *winPort) io(op usbOp, p []byte, timeout time.Duration) (int, error) {
	if w.detached {
		return 0, errUSBPending
	}
	if timeout <= 0 {
		return 0, errUSBTimeout
	}
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	ov := &windows.Overlapped{HEvent: ev}
	buf := make([]byte, len(p))
	var pin runtime.Pinner
	pin.Pin(ov)
	pin.Pin(&buf[0])
	release := func() {
		pin.Unpin()
		windows.CloseHandle(ev)
	}
	defer func() {
		if !w.detached {
			release()
		}
	}()
	var done uint32
	switch op {
	case usbRead:
		err = windows.ReadFile(w.h, buf, &done, ov)
	case usbWrite:
		copy(buf, p)
		err = windows.WriteFile(w.h, buf, &done, ov)
	case usbID:
		err = windows.DeviceIoControl(w.h, ioctlUSBPrintGet1284ID, nil, 0, &buf[0], uint32(len(buf)), nil, ov)
	}
	if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return 0, err
	}

	var n uint32
	if err != nil {
		err = w.wait(ev, timeout)
		if err != nil {
			cause := err
			var count int
			count, err, w.detached = cancelUSB(w.path, func() (int, error) {
				_ = windows.CancelIoEx(w.h, ov)
				var transferred uint32
				e := windows.GetOverlappedResult(w.h, ov, &transferred, true)
				return int(transferred), e
			}, func() {
				release()
				w.closeHandle()
			}, 50*time.Millisecond)
			if w.detached {
				return 0, errUSBPending
			}
			if count == 0 || err != nil {
				if op != usbWrite {
					return 0, cause
				}
				return count, cause
			}
			// Completion won the cancellation race. Preserve the actual count.
			n = uint32(count)
		}
	}
	if n == 0 {
		err = windows.GetOverlappedResult(w.h, ov, &n, false)
	}
	if op != usbWrite {
		if err != nil {
			return 0, err
		}
		copy(p, buf[:n])
	}
	return int(n), err
}

// Check cancellation between short waits so a foreground job can preempt a poll.
func (w *winPort) wait(ev windows.Handle, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return errUSBTimeout
		}
		if w.ctx.Done() != nil {
			left = min(left, 20*time.Millisecond)
		}
		r, err := windows.WaitForSingleObject(ev, uint32((left+time.Millisecond-1)/time.Millisecond))
		if err != nil {
			return err
		}
		if r == windows.WAIT_OBJECT_0 {
			return nil
		}
		if r != uint32(windows.WAIT_TIMEOUT) {
			return fmt.Errorf("USB wait: %d", r)
		}
	}
}

// deviceID returns the IEEE-1284 id; the first two bytes are a big-endian length.
func (w *winPort) deviceID() string {
	buf := make([]byte, 1024)
	n, err := w.io(usbID, buf, 2*time.Second)
	if err != nil || n < 2 {
		return ""
	}
	l := int(buf[0])<<8 | int(buf[1])
	if l > int(n) || l < 2 {
		l = int(n)
	}
	return strings.TrimSpace(string(buf[2:l]))
}

func (w *winPort) closeHandle() error {
	err := windows.CloseHandle(w.h)
	activePorts.Delete(w.path)
	return err
}

func (w *winPort) Close() error {
	if w.detached {
		return nil
	}
	return w.closeHandle()
}
