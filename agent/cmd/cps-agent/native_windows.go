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
	wmCreate         = 0x0001
	wmDestroy        = 0x0002
	wmClose          = 0x0010
	wmCommand        = 0x0111
	wmTimer          = 0x0113
	wmSetFont        = 0x0030
	wmPaint          = 0x000F
	wmEraseBkgnd     = 0x0014
	wmCtlColorStatic = 0x0138
	wmAppShow        = 0x8001
	wmAppResult      = 0x8002
	wmAppRefresh     = 0x8003
	wsOverlapped     = 0x00CF0000
	wsThickFrame     = 0x00040000
	wsMaximizeBox    = 0x00010000
	wsChild          = 0x40000000
	wsVisible        = 0x10000000
	wsTabStop        = 0x00010000
	wsBorder         = 0x00800000
	esAutoHScroll    = 0x0080
	esPassword       = 0x0020
	bsPushButton     = 0x00000000
	bsDefault        = 0x00000001
	bsAutoCheck      = 0x00000003
	bsGroupBox       = 0x00000007
	bmGetCheck       = 0x00F0
	bmSetCheck       = 0x00F1
	bstChecked       = 1
	ssLeft           = 0x00000000
	ssSunken         = 0x00001000
	swHide           = 0
	swShow           = 5
	cwUseDefault     = 0x80000000
	wmUser           = 0x0400
	nmClick          = 0
	buttonConnect    = 1001
	buttonReset      = 1002
	editServer       = 1101
	editToken        = 1102
	editSite         = 1103
	editAgent        = 1104
	staticStatus     = 1201
	staticHint       = 1202
	staticTitle      = 1203
	timerRefresh     = 1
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

type nativeQueueCheck struct {
	handle windows.Handle
	name   string
}

type nativePanel struct {
	panel        *panel
	config       string
	hwnd         windows.Handle
	server       windows.Handle
	token        windows.Handle
	site         windows.Handle
	agent        windows.Handle
	status       windows.Handle
	hint         windows.Handle
	header       windows.Handle
	headerSub    windows.Handle
	connect      windows.Handle
	reset        windows.Handle
	queues       []nativeQueueCheck
	resultMu     sync.Mutex
	result       nativeResult
	busy         atomic.Bool
	stopping     atomic.Bool
	ready        chan struct{}
	blueBrush    windows.Handle
	bodyBrush    windows.Handle
	footerBrush  windows.Handle
	normalFont   windows.Handle
	titleFont    windows.Handle
	subtitleFont windows.Handle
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
		cwUseDefault, cwUseDefault, 760, 640, 0, 0, uintptr(instance), 0)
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
	case wmCommand:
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
	ui.createGroup("Agent information", 20, 266, 700, 100)
	ui.createStatic("Site", 0, 40, 298, 45, 20, 12)
	ui.site = ui.createEdit("", editSite, 90, 294, 260, 30, false)
	ui.createStatic("Agent ID", 0, 370, 298, 70, 20, 12)
	ui.agent = ui.createEdit("", editAgent, 465, 294, 245, 30, false)
	ui.createGroup("Printers to connect", 20, 378, 700, 128)
	ui.createStatic("Select the Windows printers to connect.", 0, 38, 402, 300, 20, 12)
	ui.hint = ui.createStatic("Detected from attached Windows printers", staticHint, 360, 402, 350, 20, 12)
	ui.createQueueChecks()
	ui.reset = ui.createButton("Reset credential", buttonReset, 390, 514, 160, 34, false)
	ui.connect = ui.createButton("Save settings", buttonConnect, 560, 514, 160, 34, true)
	ui.status = ui.createStatic("", staticStatus, 32, 552, 680, 32, 12)
	for _, h := range []windows.Handle{ui.server, ui.token, ui.site, ui.agent, ui.connect, ui.reset, ui.status, ui.hint} {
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
}

func (ui *nativePanel) createQueueChecks() {
	cfg := ui.panel.current()
	if cfg.WindowsBackend == "direct_usb" {
		setText(ui.hint, "Direct USB mode discovers printers automatically")
		return
	}
	var names []string
	if len(cfg.WindowsQueues) > 0 {
		for _, q := range cfg.WindowsQueues {
			if q.Name != "" {
				names = append(names, q.Name)
			}
		}
	} else {
		names = autoDiscoveredQueueNames()
	}
	selected := map[string]bool{}
	for _, q := range cfg.WindowsQueues {
		selected[strings.ToLower(q.Name)] = true
	}
	font := uintptr(ui.normalFont)
	for i, name := range names {
		h := ui.createCheck(name, 1300+i, 60, 430+i*24, 650, 22)
		sendMessage.Call(uintptr(h), wmSetFont, font, 1)
		if selected[strings.ToLower(name)] || len(selected) == 0 {
			sendMessage.Call(uintptr(h), bmSetCheck, bstChecked, 0)
		}
		ui.queues = append(ui.queues, nativeQueueCheck{handle: h, name: name})
	}
	if len(names) == 0 {
		setText(ui.hint, "No matching Windows printer queue found")
	}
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
	if ui.busy.Swap(true) {
		return
	}
	setText(ui.status, "Connecting…")
	setText(ui.connect, "Working…")
	server, token, site, agentID := getText(ui.server), getText(ui.token), getText(ui.site), getText(ui.agent)
	var queues []windowsQueue
	for _, check := range ui.queues {
		checked, _, _ := sendMessage.Call(uintptr(check.handle), bmGetCheck, 0, 0)
		if checked == bstChecked {
			queues = append(queues, windowsQueue{Name: check.name, Format: dualLabel})
		}
	}
	go func() {
		cfg := ui.panel.current()
		before := cfg
		backend := cfg.WindowsBackend
		if backend == "" {
			backend = "spooler"
		}
		if backend == "direct_usb" {
			queues = nil
		}
		f := panelConfig{ServerURL: server, Site: site, AgentID: agentID, WindowsBackend: backend,
			WindowsQueues: queues, SpoolTimeoutSeconds: cfg.SpoolTimeoutSeconds,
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
	if err != nil {
		setText(ui.status, err.Error())
	} else {
		setText(ui.token, "")
		setText(ui.status, "Saved. The agent is restarting.")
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
