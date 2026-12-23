//go:build gui && windows

package main

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wmCreate           = 0x0001
	wmDestroy          = 0x0002
	wmClose            = 0x0010
	wmCommand          = 0x0111
	wmTimer            = 0x0113
	wmSetFont          = 0x0030
	wmPaint            = 0x000F
	wmEraseBkgnd       = 0x0014
	wmCtlColorStatic   = 0x0138
	wmAppShow          = 0x8001
	wmAppResult        = 0x8002
	wmAppRefresh       = 0x8003
	wsOverlapped       = 0x00CF0000
	wsThickFrame       = 0x00040000
	wsMaximizeBox      = 0x00010000
	wsChild            = 0x40000000
	wsVisible          = 0x10000000
	wsTabStop          = 0x00010000
	wsBorder           = 0x00800000
	esAutoHScroll      = 0x0080
	esPassword         = 0x0020
	bsPushButton       = 0x00000000
	bsDefault          = 0x00000001
	bsAutoCheck        = 0x00000003
	bsGroupBox         = 0x00000007
	bmGetCheck         = 0x00F0
	bmSetCheck         = 0x00F1
	bstChecked         = 1
	ssLeft             = 0x00000000
	ssSunken           = 0x00001000
	swHide             = 0
	swShow             = 5
	cwUseDefault       = 0x80000000
	wmUser             = 0x0400
	nmClick            = 0
	buttonConnect      = 1001
	buttonReset        = 1002
	editServer         = 1101
	editToken          = 1102
	editSite           = 1103
	editAgent          = 1104
	staticStatus       = 1201
	staticHint         = 1202
	staticTitle        = 1203
	backendSelect      = 1400
	buttonScan         = 1401
	buttonPrev         = 1402
	buttonNext         = 1403
	pollingSelect      = 1404
	cbAddString        = 0x0143
	cbSetCurSel        = 0x014e
	cbGetCurSel        = 0x0147
	cbSelectionChanged = 1
	printersPerPage    = 3
	timerRefresh       = 1
)

var (
	user32          = windows.NewLazySystemDLL("user32.dll")
	registerClassEx = user32.NewProc("RegisterClassExW")
	createWindowEx  = user32.NewProc("CreateWindowExW")
	defWindowProc   = user32.NewProc("DefWindowProcW")
	getMessage      = user32.NewProc("GetMessageW")
	translateMsg    = user32.NewProc("TranslateMessage")
	dispatchMsg     = user32.NewProc("DispatchMessageW")
	postQuit        = user32.NewProc("PostQuitMessage")
	postMessage     = user32.NewProc("PostMessageW")
	showWindow      = user32.NewProc("ShowWindow")
	updateWindow    = user32.NewProc("UpdateWindow")
	destroyWindow   = user32.NewProc("DestroyWindow")
	setWindowText   = user32.NewProc("SetWindowTextW")
	getWindowText   = user32.NewProc("GetWindowTextW")
	getWindowLen    = user32.NewProc("GetWindowTextLengthW")
	sendMessage     = user32.NewProc("SendMessageW")
	setTimer        = user32.NewProc("SetTimer")
	killTimer       = user32.NewProc("KillTimer")
	enableWindow    = user32.NewProc("EnableWindow")
	messageBox      = user32.NewProc("MessageBoxW")
	getStockObject  = windows.NewLazySystemDLL("gdi32.dll").NewProc("GetStockObject")
	createFont      = windows.NewLazySystemDLL("gdi32.dll").NewProc("CreateFontW")
	beginPaint      = user32.NewProc("BeginPaint")
	endPaint        = user32.NewProc("EndPaint")
	getClientRect   = user32.NewProc("GetClientRect")
	winFillRect     = user32.NewProc("FillRect")
	createBrush     = windows.NewLazySystemDLL("gdi32.dll").NewProc("CreateSolidBrush")
	deleteObject    = windows.NewLazySystemDLL("gdi32.dll").NewProc("DeleteObject")
	setTextColor    = windows.NewLazySystemDLL("gdi32.dll").NewProc("SetTextColor")
	setBkMode       = windows.NewLazySystemDLL("gdi32.dll").NewProc("SetBkMode")
)

type nativeRect struct{ left, top, right, bottom int32 }

type nativePaint struct {
	hdc       windows.Handle
	erase     int32
	paintRect nativeRect
	restore   int32
	incUpdate int32
	reserved  [32]byte
}

type nativeMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
	private uint32
}

type nativeWndClassEx struct {
	cbSize     uint32
	style      uint32
	proc       uintptr
	clsExtra   int32
	wndExtra   int32
	instance   windows.Handle
	icon       windows.Handle
	cursor     windows.Handle
	background windows.Handle
	menu       *uint16
	className  *uint16
	smallIcon  windows.Handle
}

type nativeResult struct {
	err error
}

type nativePrinterCheck struct {
	handle, format windows.Handle
	choice         setupPrinterChoice
}

type nativePanel struct {
	panel                     *panel
	config                    string
	hwnd                      windows.Handle
	server                    windows.Handle
	token                     windows.Handle
	site                      windows.Handle
	agent                     windows.Handle
	polling                   windows.Handle
	status                    windows.Handle
	hint                      windows.Handle
	header                    windows.Handle
	headerSub                 windows.Handle
	connect                   windows.Handle
	reset                     windows.Handle
	backend, scan, prev, next windows.Handle
	printers                  []nativePrinterCheck
	page                      int
	scanning                  bool
	discoveryErr              error
	discovered                []setupPrinterChoice
	resultMu                  sync.Mutex
	result                    nativeResult
	busy                      atomic.Bool
	stopping                  atomic.Bool
	ready                     chan struct{}
	blueBrush                 windows.Handle
	bodyBrush                 windows.Handle
	footerBrush               windows.Handle
	normalFont                windows.Handle
	titleFont                 windows.Handle
	subtitleFont              windows.Handle
}

var nativePanelInstance *nativePanel

func startNativePanel(ctx context.Context, p *panel, configPath string) (func(), func(), error) {
	ui := &nativePanel{panel: p, config: configPath, ready: make(chan struct{})}
	nativePanelInstance = ui
	go ui.run(ctx)
	select {
	case <-ui.ready:
		if ui.hwnd == 0 {
			return nil, nil, fmt.Errorf("native settings window could not be created")
		}
		return func() { ui.show() }, func() { ui.stop() }, nil
	case <-time.After(5 * time.Second):
		return nil, nil, fmt.Errorf("native settings window did not start")
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

func (ui *nativePanel) run(ctx context.Context) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	class, _ := windows.UTF16PtrFromString("CPSAgentNativePanel")
	proc := windows.NewCallback(nativeWndProc)
	instance := windows.Handle(0)
	classDef := nativeWndClassEx{cbSize: uint32(unsafe.Sizeof(nativeWndClassEx{})), proc: proc, instance: instance, className: class, background: windows.Handle(6)}
	registerClassEx.Call(uintptr(unsafe.Pointer(&classDef)))
	ui.blueBrush = windows.Handle(mustCallHandle(createBrush, 0x00FFFFFF))
	ui.bodyBrush = windows.Handle(mustCallHandle(createBrush, 0x00F4F4F4))
	ui.footerBrush = windows.Handle(mustCallHandle(createBrush, 0x00E8E8E8))
	ui.normalFont = makeUIFont(-12, 400)
	ui.titleFont = makeUIFont(-24, 700)
	ui.subtitleFont = makeUIFont(-15, 400)
	title, _ := windows.UTF16PtrFromString("CPS Agent")
	windowStyle := wsOverlapped &^ (wsThickFrame | wsMaximizeBox)
	hwnd, _, _ := createWindowEx.Call(0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)), uintptr(windowStyle),
		cwUseDefault, cwUseDefault, 760, 710, 0, 0, uintptr(instance), 0)
	if hwnd == 0 {
		close(ui.ready)
		return
	}
	ui.hwnd = windows.Handle(hwnd)
	ui.refresh()
	setTimer.Call(hwnd, timerRefresh, 1000, 0)
	close(ui.ready)
	go func() {
		<-ctx.Done()
		ui.stop()
	}()
	var msg nativeMsg
	for {
		r, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		translateMsg.Call(uintptr(unsafe.Pointer(&msg)))
		dispatchMsg.Call(uintptr(unsafe.Pointer(&msg)))
	}
	killTimer.Call(hwnd, timerRefresh)
}

func (ui *nativePanel) show() {
	if ui.hwnd != 0 {
		postMessage.Call(uintptr(ui.hwnd), wmAppShow, 0, 0)
	}
}

func (ui *nativePanel) stop() {
	if ui.hwnd == 0 || ui.stopping.Swap(true) {
		return
	}
	postMessage.Call(uintptr(ui.hwnd), wmClose, 0, 0)
}

func nativeWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	ui := nativePanelInstance
	if ui == nil {
		r, _, _ := defWindowProc.Call(hwnd, uintptr(msg), wParam, lParam)
		return r
	}
	switch msg {
	case wmCreate:
		ui.hwnd = windows.Handle(hwnd)
		ui.createControls()
		return 0
	case wmPaint:
		ui.paint(hwnd)
		return 0
	case wmEraseBkgnd:
		return 1
	case wmCtlColorStatic:
		if windows.Handle(lParam) == ui.header {
			setTextColor.Call(wParam, 0x00864F1D)
			setBkMode.Call(wParam, 1)
			return uintptr(ui.blueBrush)
		}
		if windows.Handle(lParam) == ui.headerSub {
			setTextColor.Call(wParam, 0x00666666)
			setBkMode.Call(wParam, 1)
			return uintptr(ui.blueBrush)
		}
		if windows.Handle(lParam) == ui.status {
			setTextColor.Call(wParam, 0x00349C34)
			setBkMode.Call(wParam, 1)
			return uintptr(ui.footerBrush)
		}
		if windows.Handle(lParam) == ui.hint {
			setTextColor.Call(wParam, 0x00666666)
		} else {
			setTextColor.Call(wParam, 0x00000000)
		}
		setBkMode.Call(wParam, 1)
		return uintptr(ui.bodyBrush)
	case wmAppRefresh:
		ui.finishDiscovery()
		return 0
	case wmCommand:
		switch uint16(wParam) {
		case backendSelect:
			if uint16(wParam>>16) == cbSelectionChanged {
				ui.discover()
			}
			return 0
		case buttonScan:
			ui.discover()
			return 0
		case buttonNext:
			ui.showPrinters(ui.page + 1)
			return 0
		case buttonPrev:
			ui.showPrinters(ui.page - 1)
			return 0
		}
		if uint16(wParam) == buttonConnect && uint16(wParam>>16) == 0 {
			ui.submit()
			return 0
		}
		if uint16(wParam) == buttonReset && uint16(wParam>>16) == 0 {
			ui.resetCredential()
			return 0
		}
	case wmTimer:
		ui.refresh()
	case wmAppShow:
		if len(ui.printers) == 0 {
			ui.discover()
		}
		ui.refresh()
		showWindow.Call(hwnd, swShow)
		updateWindow.Call(hwnd)
	case wmAppResult:
		ui.finishSubmit()
	case wmClose:
		if ui.stopping.Load() {
			destroyWindow.Call(hwnd)
		} else {
			showWindow.Call(hwnd, swHide)
		}
		return 0
	case wmDestroy:
		if ui.blueBrush != 0 {
			deleteObject.Call(uintptr(ui.blueBrush))
		}
		if ui.bodyBrush != 0 {
			deleteObject.Call(uintptr(ui.bodyBrush))
		}
		if ui.footerBrush != 0 {
			deleteObject.Call(uintptr(ui.footerBrush))
		}
		for _, font := range []windows.Handle{ui.normalFont, ui.titleFont, ui.subtitleFont} {
			if font != 0 {
				deleteObject.Call(uintptr(font))
			}
		}
		postQuit.Call(0)
		return 0
	}
	r, _, _ := defWindowProc.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func (ui *nativePanel) paint(hwnd uintptr) {
	var ps nativePaint
	hdc, _, _ := beginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
	var client nativeRect
	getClientRect.Call(hwnd, uintptr(unsafe.Pointer(&client)))
	body := nativeRect{top: 100, right: client.right, bottom: client.bottom - 32}
	header := nativeRect{right: client.right, bottom: 100}
	footer := nativeRect{top: client.bottom - 32, right: client.right, bottom: client.bottom}
	winFillRect.Call(hdc, uintptr(unsafe.Pointer(&body)), uintptr(ui.bodyBrush))
	winFillRect.Call(hdc, uintptr(unsafe.Pointer(&header)), uintptr(ui.blueBrush))
	winFillRect.Call(hdc, uintptr(unsafe.Pointer(&footer)), uintptr(ui.footerBrush))
	endPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
}

func (ui *nativePanel) createControls() {
	ui.header = ui.createStatic("CPS Agent", staticTitle, 78, 18, 640, 34, 18)
	ui.headerSub = ui.createStatic("Connect this PC to the print server", staticHint, 80, 54, 640, 22, 14)
	ui.createGroup("Server connection", 20, 112, 700, 142)
	ui.createStatic("Server address", 0, 40, 142, 130, 20, 12)
	ui.server = ui.createEdit("", editServer, 190, 138, 520, 30, false)
	ui.createStatic("Enrollment token", 0, 40, 182, 130, 20, 12)
	ui.token = ui.createEdit("", editToken, 190, 178, 520, 30, true)
	ui.createStatic("Queue polling", 0, 40, 220, 130, 20, 12)
	ui.polling = ui.createCombo(pollingSelect, 190, 216, 520, []string{
		"Balanced (100 ms active, up to 1 s idle)",
		"Responsive (100 ms active, up to 500 ms idle)",
	})
	ui.createGroup("Agent information", 20, 266, 700, 100)
	ui.createStatic("Site", 0, 40, 298, 45, 20, 12)
	ui.site = ui.createEdit("", editSite, 90, 294, 260, 30, false)
	ui.createStatic("Agent ID", 0, 370, 298, 70, 20, 12)
	ui.agent = ui.createEdit("", editAgent, 465, 294, 245, 30, false)
	ui.createGroup("Printers to connect", 20, 378, 700, 192)
	ui.backend = ui.createCombo(backendSelect, 40, 401, 185, []string{"Windows spooler", "Direct USB"})
	if strings.EqualFold(strings.TrimSpace(ui.panel.current().WindowsBackend), "direct_usb") {
		sendMessage.Call(uintptr(ui.backend), cbSetCurSel, 1, 0)
	}
	ui.scan = ui.createButton("Refresh", buttonScan, 240, 400, 85, 26, false)
	ui.prev = ui.createButton("Prev", buttonPrev, 614, 400, 44, 26, false)
	ui.next = ui.createButton("Next", buttonNext, 660, 400, 44, 26, false)
	ui.hint = ui.createStatic("", staticHint, 40, 539, 660, 24, 12)
	ui.reset = ui.createButton("Reset credential", buttonReset, 390, 578, 160, 34, false)
	ui.connect = ui.createButton("Save settings", buttonConnect, 560, 578, 160, 34, true)
	ui.status = ui.createStatic("", staticStatus, 32, 618, 680, 40, 12)
	for _, h := range []windows.Handle{ui.server, ui.token, ui.site, ui.agent, ui.connect, ui.reset, ui.status, ui.hint, ui.scan, ui.prev, ui.next} {
		sendMessage.Call(uintptr(h), wmSetFont, uintptr(ui.normalFont), 1)
	}
	sendMessage.Call(uintptr(ui.header), wmSetFont, uintptr(ui.titleFont), 1)
	sendMessage.Call(uintptr(ui.headerSub), wmSetFont, uintptr(ui.subtitleFont), 1)
	ui.populateFields()
	ui.refresh()
}

func (ui *nativePanel) populateFields() {
	cfg := ui.panel.current()
	setText(ui.server, cfg.ServerURL)
	setText(ui.site, cfg.Site)
	setText(ui.agent, cfg.AgentID)
	sendMessage.Call(uintptr(ui.polling), cbSetCurSel, boolUint(cfg.QueuePolling == pollResponsive), 0)
}

func (ui *nativePanel) createCombo(id, x, y, w int, items []string) windows.Handle {
	const dropDownList = 3
	h := ui.create("COMBOBOX", "", wsChild|wsVisible|wsTabStop|dropDownList|0x00200000, x, y, w, 210, id)
	sendMessage.Call(uintptr(h), wmSetFont, uintptr(ui.normalFont), 1)
	for _, label := range items {
		p, _ := windows.UTF16PtrFromString(label)
		sendMessage.Call(uintptr(h), cbAddString, 0, uintptr(unsafe.Pointer(p)))
	}
	sendMessage.Call(uintptr(h), cbSetCurSel, 0, 0)
	return h
}

func (ui *nativePanel) backendName() string {
	index, _, _ := sendMessage.Call(uintptr(ui.backend), cbGetCurSel, 0, 0)
	if index == 1 {
		return "direct_usb"
	}
	return "spooler"
}

// Only the window thread touches controls. Rebuild after a successful scan
// and disable Save until the list belongs to the selected backend.
func (ui *nativePanel) discover() {
	if ui.scanning || ui.busy.Load() {
		return
	}
	cfg := ui.panel.current()
	cfg.WindowsBackend = ui.backendName()
	ui.scanning = true
	for _, h := range []windows.Handle{ui.backend, ui.scan, ui.connect, ui.prev, ui.next} {
		enableWindow.Call(uintptr(h), 0)
	}
	for _, row := range ui.printers {
		destroyWindow.Call(uintptr(row.handle))
		if row.format != 0 {
			destroyWindow.Call(uintptr(row.format))
		}
	}
	ui.printers = nil
	setText(ui.hint, "Finding printers…")
	hwnd := ui.hwnd
	go func() {
		var live map[string]*usbPrinter
		if cfg.WindowsBackend == "direct_usb" {
			s := ui.panel.sup
			s.mu.Lock()
			running, _ := s.current.(*agent)
			s.mu.Unlock()
			if running != nil {
				_, live = running.windowsDiscoverySnapshot()
			}
		}
		devices, err := discoverPrinters(context.Background(), cfg, live)
		ui.resultMu.Lock()
		ui.discovered, ui.discoveryErr = interactivePrinterChoices(devices), err
		ui.resultMu.Unlock()
		postMessage.Call(uintptr(hwnd), wmAppRefresh, 0, 0, 0)
	}()
}

func (ui *nativePanel) finishDiscovery() {
	ui.resultMu.Lock()
	choices, err := ui.discovered, ui.discoveryErr
	ui.resultMu.Unlock()
	ui.scanning = false
	enableWindow.Call(uintptr(ui.backend), 1)
	enableWindow.Call(uintptr(ui.scan), 1)
	if err != nil {
		setText(ui.hint, "Discovery failed. Refresh to retry. "+err.Error())
		return
	}
	cfg := ui.panel.current()
	formats := []string{"RAW language required"}
	for _, f := range rawFormats {
		formats = append(formats, string(f))
	}
	for i, c := range choices {
		y := 434 + (i%printersPerPage)*34
		h := ui.createCheck(strings.ReplaceAll(c.Display, "&", "&&"), 2000+i*2, 42, y, 440, 24)
		sendMessage.Call(uintptr(h), wmSetFont, uintptr(ui.normalFont), 1)
		if c.selected(cfg) {
			sendMessage.Call(uintptr(h), bmSetCheck, bstChecked, 0)
		}
		row := nativePrinterCheck{handle: h, choice: c}
		if c.NeedsFormat {
			row.format = ui.createCombo(2001+i*2, 496, y, 205, formats)
			for n, f := range rawFormats {
				if string(f) == cfg.PrinterFormats[c.Selector] {
					sendMessage.Call(uintptr(row.format), cbSetCurSel, uintptr(n+1), 0)
				}
			}
		}
		ui.printers = append(ui.printers, row)
	}
	enableWindow.Call(uintptr(ui.connect), 1)
	ui.showPrinters(0)
}

func (ui *nativePanel) showPrinters(page int) {
	ui.page = page
	first := page * printersPerPage
	end := min(first+printersPerPage, len(ui.printers))
	for i, row := range ui.printers {
		how := uintptr(swHide)
		if i >= first && i < end {
			how = swShow
		}
		showWindow.Call(uintptr(row.handle), how)
		if row.format != 0 {
			showWindow.Call(uintptr(row.format), how)
		}
	}
	enableWindow.Call(uintptr(ui.prev), boolUint(page > 0))
	enableWindow.Call(uintptr(ui.next), boolUint(end < len(ui.printers)))
	hint := fmt.Sprintf("Printers %d–%d of %d. Only select a RAW language supported by the printer.", first+1, end, len(ui.printers))
	if end == 0 {
		hint = emptyPrinterHint(ui.backendName())
	}
	setText(ui.hint, hint)
}

func (ui *nativePanel) createCheck(text string, id, x, y, w, h int) windows.Handle {
	return ui.create("BUTTON", text, wsChild|wsVisible|wsTabStop|bsAutoCheck, x, y, w, h, id)
}

func (ui *nativePanel) createGroup(text string, x, y, w, h int) windows.Handle {
	return ui.create("BUTTON", text, wsChild|wsVisible|bsGroupBox, x, y, w, h, 0)
}

func (ui *nativePanel) createStatic(text string, id, x, y, w, h, style int) windows.Handle {
	return ui.create("STATIC", text, wsChild|wsVisible|uint32(ssLeft), x, y, w, h, id)
}

func (ui *nativePanel) createEdit(text string, id, x, y, w, h int, password bool) windows.Handle {
	style := wsChild | wsVisible | wsTabStop | wsBorder | esAutoHScroll

	if password {
		style |= esPassword
	}
	return ui.createEx(0, "EDIT", text, uint32(style), x, y, w, h, id)
}

func (ui *nativePanel) createButton(text string, id, x, y, w, h int, primary bool) windows.Handle {
	style := wsChild | wsVisible | wsTabStop | bsPushButton
	if primary {
		style |= bsDefault
	}
	return ui.create("BUTTON", text, uint32(style), x, y, w, h, id)
}

func (ui *nativePanel) create(class, text string, style uint32, x, y, w, h, id int) windows.Handle {
	return ui.createEx(0, class, text, style, x, y, w, h, id)
}

func (ui *nativePanel) createEx(exStyle uint32, class, text string, style uint32, x, y, w, h, id int) windows.Handle {
	cn, _ := windows.UTF16PtrFromString(class)
	tn, _ := windows.UTF16PtrFromString(text)
	child, _, _ := createWindowEx.Call(uintptr(exStyle), uintptr(unsafe.Pointer(cn)), uintptr(unsafe.Pointer(tn)), uintptr(style), uintptr(x), uintptr(y), uintptr(w), uintptr(h), uintptr(ui.hwnd), uintptr(id), 0, 0)
	return windows.Handle(child)
}

func (ui *nativePanel) refresh() {
	if ui.hwnd == 0 || ui.status == 0 {
		return
	}
	cfg := ui.panel.current()
	st := ui.panel.sup.State()
	status := nativeStatusLine(st)
	if st.Note != "" {
		status += "\r\n" + st.Note
	}
	setText(ui.status, status)
	setText(ui.connect, map[bool]string{true: "Save settings", false: "Connect"}[cfg.Token != ""])
	enableWindow.Call(uintptr(ui.reset), boolUint(cfg.Token != ""))
}

func nativeStatusLine(st supervisorState) string {
	line := trayLine(st)
	if st.Phase == phaseConnected {
		n := len(st.Agent.Printers)
		word := "printers"
		if n == 1 {
			word = "printer"
		}
		line = fmt.Sprintf("●  Connected · %d %s", n, word)
	}
	return line
}

func (ui *nativePanel) submit() {
	if ui.scanning || ui.busy.Load() || ui.discoveryErr != nil {
		return
	}
	cfg := ui.panel.current()
	before := cfg
	backend := ui.backendName()
	polling := pollBalanced
	if index, _, _ := sendMessage.Call(uintptr(ui.polling), cbGetCurSel, 0, 0); index == 1 {
		polling = pollResponsive
	}
	server, token, site, agentID := getText(ui.server), getText(ui.token), getText(ui.site), getText(ui.agent)
	var printers []string
	for _, row := range ui.printers {
		checked, _, _ := sendMessage.Call(uintptr(row.handle), bmGetCheck, 0, 0)
		if checked != bstChecked {
			continue
		}
		if row.format != 0 {
			n, _, _ := sendMessage.Call(uintptr(row.format), cbGetCurSel, 0, 0)
			if n == 0 || n > uintptr(len(rawFormats)) {
				setText(ui.hint, "Choose a RAW language or deselect "+row.choice.Display)
				return
			}
			if err := cfg.setPrinterFormat(row.choice.Selector, string(rawFormats[n-1])); err != nil {
				setText(ui.hint, err.Error())
				return
			}
		}
		printers = append(printers, row.choice.Selector)
	}
	// Keep saved printers that were offline during this scan.
	for _, id := range cfg.Printers {
		visible := false
		for _, row := range ui.printers {
			c := row.choice
			if configuredPrinter([]string{id}, c.Model, cfg.AgentID+"-"+c.Selector, c.Selector) {
				visible = true
				break
			}
		}
		if !visible {
			printers = append(printers, id)
		}
	}
	if len(ui.printers) > 0 && len(printers) == 0 {
		setText(ui.hint, "Select at least one printer.")
		return
	}
	ui.busy.Store(true)
	enableWindow.Call(uintptr(ui.polling), 0)
	enableWindow.Call(uintptr(ui.backend), 0)
	enableWindow.Call(uintptr(ui.scan), 0)
	setText(ui.status, "Connecting…")
	setText(ui.connect, "Working…")
	go func() {
		f := panelConfig{ServerURL: server, Site: site, AgentID: agentID, WindowsBackend: backend,
			Printers: printers, QueuePolling: polling, SpoolTimeoutSeconds: cfg.SpoolTimeoutSeconds,
			SpoolTransferTimeoutSeconds: cfg.SpoolTransferTimeoutSeconds}
		err := error(nil)
		if msg := applyForm(&cfg, f); msg != "" {
			err = fmt.Errorf("%s", msg)
		} else if strings.TrimSpace(token) == "" && (before.Token == "" || cfg.ServerURL != before.ServerURL || cfg.AgentID != before.AgentID) {
			err = fmt.Errorf("enter the enrollment token from the server")
		} else {
			if strings.TrimSpace(token) != "" {
				cfg.Token = ""
				err = ui.panel.enroll(context.Background(), &cfg, strings.TrimSpace(token))
			}
			if err == nil {
				err = ui.panel.sup.Apply(cfg)
			}
		}
		ui.resultMu.Lock()
		ui.result = nativeResult{err: err}
		ui.resultMu.Unlock()
		postMessage.Call(uintptr(ui.hwnd), wmAppResult, 0, 0)
	}()
}

func (ui *nativePanel) finishSubmit() {
	ui.resultMu.Lock()
	err := ui.result.err
	ui.result = nativeResult{}
	ui.resultMu.Unlock()
	ui.busy.Store(false)
	enableWindow.Call(uintptr(ui.polling), 1)
	enableWindow.Call(uintptr(ui.backend), 1)
	enableWindow.Call(uintptr(ui.scan), 1)
	if err != nil {
		setText(ui.hint, err.Error())
	} else {
		setText(ui.token, "")
		setText(ui.hint, "Saved. The agent is restarting.")
	}
	ui.refresh()
}

func (ui *nativePanel) resetCredential() {
	if err := ui.panel.sup.Reset(); err != nil {
		setText(ui.status, err.Error())
		return
	}
	setText(ui.token, "")
	ui.refresh()
}

func setText(hwnd windows.Handle, text string) {
	p, _ := windows.UTF16PtrFromString(text)
	setWindowText.Call(uintptr(hwnd), uintptr(unsafe.Pointer(p)))
}

func getText(hwnd windows.Handle) string {
	n, _, _ := getWindowLen.Call(uintptr(hwnd))
	buf := make([]uint16, n+1)
	if n > 0 {
		getWindowText.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&buf[0])), n+1)
	}
	return windows.UTF16ToString(buf)
}

func boolUint(v bool) uintptr {
	if v {
		return 1
	}
	return 0
}

func makeUIFont(height, weight int) windows.Handle {
	face, _ := windows.UTF16PtrFromString("Segoe UI")
	h := mustCallHandle(createFont,
		uintptr(int32(height)), 0, 0, 0, uintptr(weight),
		0, 0, 0, 1, 0, 0, 5, 0,
		uintptr(unsafe.Pointer(face)),
	)
	return windows.Handle(h)
}

func mustCallHandle(proc *windows.LazyProc, args ...uintptr) uintptr {
	h, _, _ := proc.Call(args...)
	return h
}
