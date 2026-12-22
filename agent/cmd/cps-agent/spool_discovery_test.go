package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
)

const bridgePath = `\\?\USB#VID_067B&PID_2305#6&298c69d9&0&3#{28d78fad-5a12-11d1-ae5b-0000f803a8c2}`
const nativePath = `\\?\USB#VID_1234&PID_0001#serial1#{28d78fad-5a12-11d1-ae5b-0000f803a8c2}`

func TestWindowsBackendIsolation(t *testing.T) {
	ctx := context.Background()
	spoolCalls, directCalls, opens := 0, 0, 0
	spool := func(context.Context) ([]discoveredPrinter, error) {
		spoolCalls++
		return nil, errors.New("spooler down")
	}
	direct := func(live map[string]*usbPrinter) ([]usbDevice, error) {
		directCalls++
		paths := []string{bridgePath, strings.ToLower(bridgePath), strings.Replace(bridgePath, "2305", "2305&MI_00", 1), nativePath, "unknown"}
		return identifiedUSBDevices(paths, nil, func(path string) (usbDevice, error) {
			if u := live[path]; u != nil {
				return u.dev, nil
			}
			opens++
			switch path {
			case nativePath:
				return usbDevice{Path: path, Key: instanceKey(path), ID1284: "MFG:EPSON;MDL:TM-T82;CMD:ESC/POS;"}, nil
			case "unknown":
				return usbDevice{Path: path, Key: path, ID1284: "MDL:unidentified;"}, nil
			default:
				t.Fatalf("opened blocked device %s", path)
				return usbDevice{}, nil
			}
		}), nil
	}
	discover := func(ctx context.Context, cfg Config, live map[string]*usbPrinter) ([]discoveredPrinter, error) {
		return discoverWindows(ctx, cfg, live, spool, direct)
	}
	if _, err := windowsBackends(ctx, Config{}, quiet, nil, discover); err == nil || directCalls != 0 || spoolCalls != 1 {
		t.Fatalf("fallback after spool error: %v", err)
	}
	cfg, _, err := interactiveSetup(Config{}, strings.NewReader("\n\n\ndirect_usb\n1\n"), io.Discard, discover, "token", "windows")
	if err != nil || !slices.Equal(cfg.Printers, []string{"serial1"}) || spoolCalls != 1 || directCalls != 1 || opens != 2 {
		t.Fatalf("setup %v, calls %d/%d opens %d printers %v", err, spoolCalls, directCalls, opens, cfg.Printers)
	}
	u := &usbPrinter{dev: usbDevice{Path: nativePath, Key: "serial1", ID1284: "MFG:EPSON;MDL:TM-T82;CMD:ESC/POS;"}}
	bs, err := windowsBackends(ctx, cfg, quiet, map[string]*usbPrinter{nativePath: u}, discover)
	if err != nil || len(bs) != 1 || bs[0] != u || opens != 3 || spoolCalls != 1 {
		t.Fatalf("rescan reused wrong provider or reopened live USB: %v %v", bs, err)
	}
	if got := usbInventory([]usbDevice{u.dev, u.dev}, true); len(got) != 0 {
		t.Fatal("ambiguous USB key accepted")
	}
	if _, err := windowsBackends(ctx, Config{}, quiet, nil, fakeDiscovery(discoveredPrinter{usb: u.dev})); err == nil {
		t.Fatal("accepted direct USB route in spool mode")
	}
}

func TestWindowsBackendPhysicalBinding(t *testing.T) {
	r := spoolRoute{name: "private queue", port: "USB001", driver: "ZDesigner GK888t"}
	if usbMonitor.bindInterfacePort(&r, nil) {
		t.Fatal("bound by port name alone")
	}
	if usbMonitor.bindInterfacePort(&r, map[string]string{bridgePath: "USB001", nativePath: "USB001"}) {
		t.Fatal("two present devices assigned one port")
	}
	if !usbMonitor.bindInterfacePort(&r, map[string]string{bridgePath: "USB001"}) || r.path != bridgePath {
		t.Fatal("missing cached interface association")
	}
	if usbMonitor.bindInterfacePort(&r, map[string]string{bridgePath: "USB002"}) {
		t.Fatal("accepted contradictory cached port")
	}
	paths := []string{bridgePath, nativePath}
	bindings := bindSpoolRoutes([]spoolRoute{r}, paths)
	if len(bindings) != 1 || bindings[0].Key != usbKey(instanceKey(bridgePath)) || bindings[0].printer().Profile.Driver != printer.DriverWinSpool {
		t.Fatalf("bridge: %+v", bindings)
	}
	b := bindings[0]
	data, err := json.Marshal(b)
	if err != nil || strings.Contains(string(data), r.name) || strings.Contains(string(data), r.port) || strings.Contains(string(data), "VID_") {
		t.Fatalf("leaked route %s", data)
	}
	renamed := r
	renamed.name = "new queue"
	renamed.port = "USB002"
	renamed.path = ""
	renamed.deviceID = strings.ToLower(usbInstanceID(bridgePath))
	next := bindSpoolRoutes([]spoolRoute{renamed}, paths)
	if len(next) != 1 || next[0].Token == b.Token || next[0].Key != b.Key {
		t.Fatal("rename must preserve printer id but invalidate token")
	}
	bad := r
	bad.deviceID = usbInstanceID(nativePath)
	virtual := r
	virtual.driver = "Microsoft Print To PDF"
	network := r
	network.port = "IP_10.0.0.1"
	for _, routes := range [][]spoolRoute{{bad}, {r, renamed}, {virtual}, {network}} {
		if len(bindSpoolRoutes(routes, paths)) != 0 {
			t.Fatalf("unexpected binding for %v", routes)
		}
	}
	if len(bindSpoolRoutes([]spoolRoute{r}, paths[1:])) != 0 || len(bindSpoolRoutes([]spoolRoute{r}, append(paths, strings.Replace(bridgePath, "067B", "1234", 1)))) != 0 {
		t.Fatal("absent or duplicate key matched")
	}
	renamed.deviceID = usbInstanceID(nativePath)
	pair := bindSpoolRoutes([]spoolRoute{r, renamed}, paths)
	if len(pair) != 2 {
		t.Fatal("same driver on two printers")
	}
	choices := interactivePrinterChoices([]discoveredPrinter{pair[0].printer(), pair[1].printer()})
	if choices[0].Display == choices[1].Display || !strings.Contains(choices[0].Display, choices[0].Selector) {
		t.Fatalf("indistinguishable: %v", choices)
	}
}

func TestWindowsBackendSetupAndRescan(t *testing.T) {
	ctx := context.Background()
	d := spoolBinding{Key: "dev", Model: "Generic / Text Only", Token: "first"}.printer()
	var output strings.Builder
	discover := func(ctx context.Context, c Config, live map[string]*usbPrinter) ([]discoveredPrinter, error) {
		return discoverWindows(ctx, c, live, func(context.Context) ([]discoveredPrinter, error) { return []discoveredPrinter{d}, nil }, func(map[string]*usbPrinter) ([]usbDevice, error) {
			t.Fatal("active USB in spool mode")
			return nil, nil
		})
	}
	initial := Config{AgentID: "pc", Token: "credential", Printers: []string{"dev", "offline"}}
	for _, input := range []string{"\n\n\n\n99\n", "\n\n\n\n\nbad\n", "\n\n\n\n"} {
		if _, _, err := interactiveSetup(initial, strings.NewReader(input), io.Discard, discover, "", "windows"); err == nil {
			t.Fatal("invalid selection or EOF accepted")
		}
	}
	cfg, _, err := interactiveSetup(initial, strings.NewReader("\n\n\n\n\n\n"), &output, discover, "", "windows")
	if err != nil || cfg.WindowsBackend != "spooler" || !slices.Equal(cfg.Printers, initial.Printers) || !strings.Contains(output.String(), "RAW language") {
		t.Fatalf("setup: %s %v", output.String(), err)
	}
	if bs, err := windowsBackends(ctx, cfg, quiet, nil, discover); err != nil || len(bs) != 0 {
		t.Fatal("guessed a RAW format")
	}
	cfg, _, err = interactiveSetup(cfg, strings.NewReader("\n\n\n\n\nzpl\n"), io.Discard, discover, "", "windows")
	if err != nil || cfg.PrinterFormats["dev"] != "zpl" {
		t.Fatalf("format: %v %v", cfg.PrinterFormats, err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "first") {
			t.Error("leaked binding token")
		}
		io.WriteString(w, "{}")
	}))
	defer srv.Close()
	cfg.ServerURL = srv.URL
	a := &agent{cfg: cfg, local: &localQueue{}, cli: srv.Client(), log: quiet}
	submissions := 0
	scan := func() bool {
		bs, err := windowsBackends(ctx, cfg, quiet, nil, discover)
		if err != nil || len(bs) != 1 {
			t.Fatalf("inventory %v %v", bs, err)
		}
		b := bs[0].(*spoolBackend)
		b.ready = func(_ context.Context, token string) bool { return token == d.spoolToken }
		b.submit = func(_ context.Context, token, id string, data []byte) agentapi.SpoolResult {
			submissions++
			if token != d.spoolToken {
				t.Error("stale route")
			}
			return agentapi.SpoolResult{JobID: 13, Bytes: len(data)}
		}
		return a.reconcileWindows(ctx, bs)
	}
	if !scan() || scan() {
		t.Fatal("failed initial or stable scan")
	}
	if err := a.register(ctx); err != nil {
		t.Fatal(err)
	}
	a.heartbeat(ctx)
	p := a.printers["pc-dev"]
	if p == nil || p.Driver != printer.DriverWinSpool || !slices.Equal(p.Formats, []printer.Format{"zpl"}) || p.status.State != printer.StateUnknown || a.status.LastHeartbeat == nil || submissions != 0 {
		t.Fatal("registration or heartbeat mismatch")
	}
	old := p.backend.(*spoolBackend)
	d.spoolToken = "second"
	if !scan() || old.available(ctx) || a.dispatchToken() != "" {
		t.Fatal("stale route retained after rename")
	}
	if !a.reconcileWindows(ctx, nil) || a.printerCount() != 0 {
		t.Fatal("disconnect failed")
	}
	if err := a.register(ctx); err != nil {
		t.Fatal(err)
	}
	if !scan() || a.dispatchToken() != "" {
		t.Fatal("reconnected printer must wait for registration")
	}
	if err := a.register(ctx); err != nil {
		t.Fatal(err)
	}
	p = a.printers["pc-dev"]
	b := p.backend.(*spoolBackend)
	if !b.available(ctx) || b.acceptsFormat("pdf") || b.submitQueued(ctx, p, "job", "zpl", []byte("^XA^XZ")).State != "spooled" || submissions != 1 {
		t.Fatal("invalid submission or receipt")
	}
}

func TestWindowsBackendDynamicPrintMonitor(t *testing.T) {
	// Win10 GK888t, with a synthetic serial. The cached path is lowercase.
	const path = `\\?\USB#VID_0A5F&PID_00C9#GKTEST123#{28d78fad-5a12-11d1-ae5b-0000f803a8c2}`
	r := spoolRoute{
		name: "ZDesigner GK888t", driver: "ZDesigner GK888t", port: "USB001",
		path: strings.ToLower(path), deviceID: `USB\VID_0A5F&PID_00C9\GKTEST123`,
	}
	live := map[string]string{path: "USB001"}
	monitors := usbPortMonitors{}
	monitors.add("usb001", "Dynamic Print Monitor")
	m := monitors[r.port]
	if m != dynamicMonitor || !m.bindInterfacePort(&r, live) {
		t.Fatal("matching cached identity and present USB interface rejected")
	}
	bindings := bindSpoolRoutes([]spoolRoute{r}, []string{path})
	if len(bindings) != 1 || bindings[0].Key != "GKTEST123" ||
		!slices.Equal(bindings[0].printer().Profile.Formats, []printer.Format{printer.FormatZPL}) {
		t.Fatalf("unexpected GK888t binding: %+v", bindings)
	}
	for _, ports := range []map[string]string{nil, {path: "USB002"}, {path: "USB001", nativePath: "USB001"}} {
		if m.bindInterfacePort(&r, ports) {
			t.Fatalf("accepted missing, redirected or ambiguous PnP port: %v", ports)
		}
	}
	bad := r
	bad.deviceID = usbInstanceID(nativePath)
	if m.bindInterfacePort(&bad, live) {
		t.Fatal("accepted contradictory device ID")
	}
	monitors.add("USB001", "USB Monitor")
	monitors.add("USB002", "Local Port")
	monitors.add("USB003", "USB Monitor")
	if monitors["USB001"] != unsupportedMonitor || monitors["USB002"] != unsupportedMonitor || monitors["USB003"] != usbMonitor {
		t.Fatalf("unexpected active monitors: %v", monitors)
	}
}

func TestWindowsBackendDynamicMonitorWithoutCache(t *testing.T) {
	// PL-2305 with a present USBPRINT port but no USB Monitor\Ports key.
	r := spoolRoute{name: "ZDesigner 105SL 300DPI", driver: "ZDesigner 105SL 300DPI", port: "USB001"}
	monitors := usbPortMonitors{}
	monitors.add(r.port, "Dynamic Print Monitor")
	m := monitors[r.port]
	for _, ports := range []map[string]string{nil, {bridgePath: "USB002"}, {bridgePath: "USB001", nativePath: "USB001"}, {"invalid": "USB001"}} {
		candidate := r
		if m.bindInterfacePort(&candidate, ports) {
			t.Fatalf("accepted missing, unrelated, ambiguous or invalid interface: %v", ports)
		}
	}
	if !m.bindInterfacePort(&r, map[string]string{bridgePath: "USB001"}) || r.path != bridgePath {
		t.Fatal("rejected a unique present USBPRINT port without cached metadata")
	}
	bindings := bindSpoolRoutes([]spoolRoute{r}, []string{bridgePath})
	if len(bindings) != 1 || bindings[0].Key != "usb83544256" || bindings[0].Model != r.driver {
		t.Fatalf("unexpected 105SL binding: %+v", bindings)
	}
	d := bindings[0].printer()
	if d.Profile.Driver != printer.DriverWinSpool || !slices.Equal(d.Profile.Formats, []printer.Format{printer.FormatZPL}) {
		t.Fatalf("unexpected 105SL profile: %+v", d.Profile)
	}
}
