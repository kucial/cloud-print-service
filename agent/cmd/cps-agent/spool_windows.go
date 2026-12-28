//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
	"golang.org/x/sys/windows"
)

var (
	spoolDLL     = windows.NewLazySystemDLL("winspool.drv")
	enumPrinters = spoolDLL.NewProc("EnumPrintersW")
	openPrinter  = spoolDLL.NewProc("OpenPrinterW")
	closePrinter = spoolDLL.NewProc("ClosePrinter")
	startDoc     = spoolDLL.NewProc("StartDocPrinterW")
	startPage    = spoolDLL.NewProc("StartPagePrinter")
	writePrinter = spoolDLL.NewProc("WritePrinter")
	endPage      = spoolDLL.NewProc("EndPagePrinter")
	endDoc       = spoolDLL.NewProc("EndDocPrinter")
	abortPrinter = spoolDLL.NewProc("AbortPrinter")
)

// Only the child process loads printer drivers. A blocked provider cannot hold
// up the tray, service control handler, or a different queue indefinitely.
func init() {
	submitWindows = runSpoolChild
	spoolReady = windowsQueueReady
	observeWindows = windowsSpoolStatus
	if len(os.Args) == 5 && os.Args[1] == "--internal-cps-status" {
		winID, err := strconv.ParseUint(os.Args[4], 10, 32)
		if err != nil || winID == 0 {
			os.Exit(1)
		}
		fmt.Print(readSpoolStatus(os.Args[2], os.Args[3], uint32(winID)))
		os.Exit(0)
	}
	if len(os.Args) == 2 && os.Args[1] == "--internal-cps-discover" {
		bindings, err := installedBindings()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if json.NewEncoder(os.Stdout).Encode(bindings) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) == 3 && os.Args[1] == "--internal-cps-idle" {
		if idleQueue(os.Args[2]) {
			os.Exit(0)
		}
		os.Exit(1)
	}
	if len(os.Args) == 4 && os.Args[1] == "--internal-cps-raw" {
		result := agentapi.SpoolResult{Rejected: true, Error: "invalid RAW document"}
		data, err := io.ReadAll(io.LimitReader(os.Stdin, agentapi.MaxSpoolBytes+1))
		if err == nil && len(data) > 0 && len(data) <= agentapi.MaxSpoolBytes {
			result = printWindowsRAW(os.Args[2], os.Args[3], data)
		}
		if json.NewEncoder(os.Stdout).Encode(result) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// Query the Windows queue only. No USB probe, reset or cancellation.
func openLocalQueue(token string) windows.Handle {
	queue, err := installedQueue(token)
	if err != nil {
		return 0
	}
	ptr, err := windows.UTF16PtrFromString(queue)
	if err != nil {
		return 0
	}
	var h windows.Handle
	ok, _, _ := openPrinter.Call(uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&h)), 0)
	if ok == 0 {
		return 0
	}
	return h
}

func idleQueue(token string) bool {
	h := openLocalQueue(token)
	if h == 0 {
		return false
	}
	defer closePrinter.Call(uintptr(h))
	var needed, count uint32
	// With no buffer EnumJobs succeeds only if there is no job to return.
	ok, _, _ := spoolDLL.NewProc("EnumJobsW").Call(uintptr(h), 0, 1, 1, 0, 0, uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&count)))
	return ok != 0 && needed == 0 && count == 0
}
func windowsQueueReady(ctx context.Context, token string) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--internal-cps-idle", token)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run() == nil
}

func runSpoolChild(ctx context.Context, token, id string, data []byte) agentapi.SpoolResult {
	exe, err := os.Executable()
	if err != nil {
		return agentapi.SpoolResult{Rejected: true, Error: err.Error()}
	}
	cmd := exec.CommandContext(ctx, exe, "--internal-cps-raw", token, id)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.WaitDelay = time.Second
	cmd.Stdin = bytes.NewReader(data)
	output, err := cmd.Output()
	if err != nil && cmd.Process == nil {
		return agentapi.SpoolResult{Rejected: true, Retryable: true, Error: err.Error()}
	}
	// Once the process starts, a timeout or missing reply cannot prove
	// how far it got. Never infer a safe retry from a missing job ID.
	if ctx.Err() != nil {
		return agentapi.SpoolResult{Error: ctx.Err().Error()}
	}
	if err != nil {
		return agentapi.SpoolResult{Error: err.Error()}
	}
	var r agentapi.SpoolResult
	if json.Unmarshal(output, &r) != nil {
		return agentapi.SpoolResult{Error: "invalid Windows helper response"}
	}
	return r
}

// PRINTER_INFO_2W. Use pointer-sized fields so both Win32 and Win64
// have the native alignment, including the unused pointers.
type printerInfo2 struct {
	server, name, share, port, driver                                    *uint16
	unused                                                               [8]uintptr
	attributes, priority, defaultPriority, start, end, status, jobs, ppm uint32
}

func listSpoolPrinters(ctx context.Context) ([]discoveredPrinter, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--internal-cps-discover")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.WaitDelay = time.Second
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok && len(e.Stderr) != 0 {
			return nil, fmt.Errorf("Windows printer discovery: %s", strings.TrimSpace(string(e.Stderr)))
		}
		return nil, err
	}
	var bindings []spoolBinding
	if err = json.Unmarshal(data, &bindings); err != nil {
		return nil, err
	}
	var printers []discoveredPrinter
	for _, b := range bindings {
		printers = append(printers, b.printer())
	}
	return printers, nil
}

var errQueueMissing = errors.New("queue is not installed for the Windows agent account")

func checkQueueSize(ok uintptr, size uint32, err error) error {
	if ok == 0 && !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return fmt.Errorf("EnumPrinters: %w", err)
	}
	if ok != 0 && size == 0 {
		return errQueueMissing
	}
	if size == 0 || size > 16<<20 {
		return fmt.Errorf("invalid EnumPrinters buffer size %d", size)
	}
	return nil
}

// Call only for completed operations that cannot have submitted a document.
func queueFailure(err error) agentapi.SpoolResult {
	permanent := errors.Is(err, errQueueMissing) || errors.Is(err, windows.ERROR_INVALID_PRINTER_NAME) ||
		errors.Is(err, windows.ERROR_INVALID_DATATYPE) || errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	return agentapi.SpoolResult{Rejected: true, Retryable: !permanent, Error: err.Error()}
}

// Every child takes a fresh snapshot before opening a queue.
// Never call OpenPrinter with a name received from the parent.
func installedQueue(token string) (string, error) {
	bindings, err := installedBindings()
	if err != nil {
		return "", err
	}
	for _, b := range bindings {
		if b.Token == token {
			return b.queue, nil
		}
	}
	return "", errQueueMissing
}

func installedBindings() ([]spoolBinding, error) {
	const local = 2 // PRINTER_ENUM_LOCAL
	var size, count uint32
	ok, _, err := enumPrinters.Call(local, 0, 2, 0, 0, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)))
	if err := checkQueueSize(ok, size, err); err != nil {
		if errors.Is(err, errQueueMissing) {
			return nil, nil
		}
		return nil, err
	}
	buf := make([]byte, size)
	ok, _, err = enumPrinters.Call(local, 0, 2, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)))
	if ok == 0 {
		return nil, fmt.Errorf("EnumPrinters: %w", err)
	}
	if uintptr(count) > uintptr(len(buf))/unsafe.Sizeof(printerInfo2{}) {
		return nil, errors.New("invalid printer list")
	}
	var routes []spoolRoute
	for _, p := range unsafe.Slice((*printerInfo2)(unsafe.Pointer(&buf[0])), count) {
		if p.attributes&0x10 != 0 || p.name == nil || p.port == nil {
			continue
		} // PRINTER_ATTRIBUTE_NETWORK
		name, port := windows.UTF16PtrToString(p.name), windows.UTF16PtrToString(p.port)
		if strings.HasPrefix(name, `\\`) || strings.Contains(port, ",") {
			continue
		}
		var driver string
		if p.driver != nil {
			driver = windows.UTF16PtrToString(p.driver)
		}
		routes = append(routes, spoolRoute{name: name, port: port, driver: driver})
	}
	return resolveLocalRoutes(routes)
}

func printWindowsRAW(token, id string, data []byte) (result agentapi.SpoolResult) {
	result.Rejected = true
	name, err := installedQueue(token)
	if err != nil {
		return queueFailure(err)
	}
	q, err := windows.UTF16PtrFromString(name)
	if err != nil {
		result.Error = err.Error()
		return
	}
	var h windows.Handle
	ok, _, err := openPrinter.Call(uintptr(unsafe.Pointer(q)), uintptr(unsafe.Pointer(&h)), 0)
	if ok == 0 {
		return queueFailure(fmt.Errorf("OpenPrinter: %w", err))
	}
	defer closePrinter.Call(uintptr(h))
	doc, err := windows.UTF16PtrFromString("CPS " + id)
	if err != nil {
		result.Error = err.Error()
		return
	}
	raw, _ := windows.UTF16PtrFromString("RAW")
	info := struct{ title, output, datatype *uint16 }{doc, nil, raw}
	job, _, err := startDoc.Call(uintptr(h), 1, uintptr(unsafe.Pointer(&info)))
	if job == 0 {
		return queueFailure(fmt.Errorf("StartDocPrinter: %w", err))
	}
	result.Rejected = false
	result.JobID = uint32(job)
	defer func() {
		if result.Error != "" {
			abortPrinter.Call(uintptr(h))
		} // current document on our own handle only
	}()
	if ok, _, err = startPage.Call(uintptr(h)); ok == 0 {
		result.Error = fmt.Sprintf("StartPagePrinter: %v", err)
		return
	}
	var n uint32
	ok, _, err = writePrinter.Call(uintptr(h), uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), uintptr(unsafe.Pointer(&n)))
	result.Bytes = int(n)
	if ok == 0 {
		result.Error = fmt.Sprintf("WritePrinter: %v", err)
		return
	}
	if int(n) != len(data) {
		result.Error = io.ErrShortWrite.Error()
		return
	}
	if ok, _, err = endPage.Call(uintptr(h)); ok == 0 {
		result.Error = fmt.Sprintf("EndPagePrinter: %v", err)
		return
	}
	if ok, _, err = endDoc.Call(uintptr(h)); ok == 0 {
		result.Error = fmt.Sprintf("EndDocPrinter: %v", err)
	}
	return
}

// Isolate blocking spooler calls in the same way as submission and discovery.
// Only the normalized status crosses the process boundary.
func windowsSpoolStatus(ctx context.Context, token, id string, winID uint32) printer.SpoolerStatus {
	exe, err := os.Executable()
	if err != nil {
		return printer.SpoolUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--internal-cps-status", token, id, strconv.FormatUint(uint64(winID), 10))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	status := printer.SpoolerStatus(out)
	if err != nil || !status.Valid() {
		return printer.SpoolUnavailable
	}
	return status
}

// Native JOB_INFO_1W layout, including pointer alignment on Win32 and Win64.
type jobInfo1 struct {
	id                                                   uint32
	queue, machine, user, document, datatype, statusText *uint16
	status, priority, position, totalPages, pagesPrinted uint32
	submitted                                            windows.Systemtime
}

func readSpoolStatus(token, id string, winID uint32) printer.SpoolerStatus {
	h := openLocalQueue(token)
	if h == 0 {
		return printer.SpoolUnavailable
	}
	defer closePrinter.Call(uintptr(h))
	// A successful, complete snapshot distinguishes absence from a failed
	// query. Never infer completion or deletion from a missing queue entry.
	const limit = 1024
	var needed, count uint32
	buf := make([]byte, 64<<10)
	enum := spoolDLL.NewProc("EnumJobsW")
	for {
		ok, _, err := enum.Call(uintptr(h), 0, limit, 1, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&count)))
		if ok != 0 {
			break
		}
		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) || needed <= uint32(len(buf)) || needed > 4<<20 {
			return printer.SpoolUnavailable
		}
		buf = make([]byte, needed)
	}
	if uintptr(count) > uintptr(len(buf))/unsafe.Sizeof(jobInfo1{}) {
		return printer.SpoolUnavailable
	}
	for _, j := range unsafe.Slice((*jobInfo1)(unsafe.Pointer(&buf[0])), count) {
		if j.id == winID {
			return matchingSpoolStatus(id, windows.UTF16PtrToString(j.document), j.status)
		}
	}
	if count >= limit {
		return printer.SpoolUnavailable
	}
	return printer.SpoolRemoved
}
