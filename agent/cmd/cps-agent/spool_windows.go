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
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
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
func idleQueue(name string) bool {
	queue, err := installedQueue(name)
	if err != nil {
		return false
	}
	ptr, err := windows.UTF16PtrFromString(queue)
	if err != nil {
		return false
	}
	var h windows.Handle
	ok, _, _ := openPrinter.Call(uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&h)), 0)
	if ok == 0 {
		return false
	}
	defer closePrinter.Call(uintptr(h))
	var needed, count uint32
	// With no buffer EnumJobs succeeds only if there is no job to return.
	ok, _, _ = spoolDLL.NewProc("EnumJobsW").Call(uintptr(h), 0, 1, 1, 0, 0, uintptr(unsafe.Pointer(&needed)), uintptr(unsafe.Pointer(&count)))
	return ok != 0 && needed == 0 && count == 0
}
func windowsQueueReady(ctx context.Context, queue string) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--internal-cps-idle", queue)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run() == nil
}

func runSpoolChild(ctx context.Context, queue, id string, data []byte) agentapi.SpoolResult {
	exe, err := os.Executable()
	if err != nil {
		return agentapi.SpoolResult{Rejected: true, Error: err.Error()}
	}
	cmd := exec.CommandContext(ctx, exe, "--internal-cps-raw", queue, id)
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

type printerInfo4 struct {
	name, server *uint16
	attributes   uint32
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

// Resolve only a local queue or an installed connection visible to this account.
// Never pass arbitrary port names or remote targets straight to OpenPrinter.
func installedQueue(name string) (string, error) {
	queues, err := installedQueues()
	if err != nil {
		return "", err
	}
	for _, queue := range queues {
		if strings.EqualFold(queue, name) {
			return queue, nil
		}
	}
	return "", errQueueMissing
}

// installedQueues resolves only local queues and installed connections visible
// to this account. It never returns arbitrary port names or remote targets.
func installedQueues() ([]string, error) {
	const flags = 2 | 4 // PRINTER_ENUM_LOCAL | PRINTER_ENUM_CONNECTIONS
	var size, count uint32
	ok, _, err := enumPrinters.Call(flags, 0, 4, 0, 0, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)))
	if ok == 0 && !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return nil, fmt.Errorf("EnumPrinters: %w", err)
	}
	if size == 0 {
		return []string{}, nil
	}
	if size > 16<<20 {
		return nil, fmt.Errorf("invalid EnumPrinters buffer size %d", size)
	}
	buf := make([]byte, size)
	ok, _, err = enumPrinters.Call(flags, 0, 4, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)))
	if ok == 0 {
		return nil, fmt.Errorf("EnumPrinters: %w", err)
	}
	if uintptr(count) > uintptr(len(buf))/unsafe.Sizeof(printerInfo4{}) {
		return nil, errors.New("invalid printer list")
	}
	queues := make([]string, 0, count)
	for _, p := range unsafe.Slice((*printerInfo4)(unsafe.Pointer(&buf[0])), count) {
		if n := windows.UTF16PtrToString(p.name); n != "" {
			queues = append(queues, n)
		}
	}
	sort.Slice(queues, func(i, j int) bool { return strings.ToLower(queues[i]) < strings.ToLower(queues[j]) })
	return queues, nil
}

func printWindowsRAW(queue, id string, data []byte) (result agentapi.SpoolResult) {
	result.Rejected = true
	name, err := installedQueue(queue)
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
