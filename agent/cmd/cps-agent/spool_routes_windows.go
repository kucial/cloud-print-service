//go:build windows && !cps_smoke

package main

import (
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func resolveLocalRoutes(routes []spoolRoute) ([]spoolBinding, error) {
	paths, err := listDeviceInterfaces(&guidUSBPrint, windows.CM_GET_DEVICE_INTERFACE_LIST_PRESENT)
	if err != nil {
		return nil, err
	}
	ports, err := usbMonitorPorts()
	if err != nil {
		return nil, err
	}
	interfacePorts := make(map[string]string)
	for _, path := range paths {
		port, err := interfacePort(path)
		if err != nil {
			return nil, err
		}
		if port != "" {
			interfacePorts[path] = port
		}
	}
	var attached []spoolRoute
	for _, r := range routes {
		if !ports[strings.ToUpper(r.port)] {
			continue
		}
		route, err := monitorRoute(r.name, r.port, r.driver)
		if err != nil {
			return nil, err
		}
		if bindInterfacePort(&route, interfacePorts) {
			attached = append(attached, route)
		}
	}
	return bindSpoolRoutes(attached, paths), nil
}

// A local file port can also be named USB001. Require the active port
// monitor to agree with the cache before trusting any stored association.
func usbMonitorPorts() (map[string]bool, error) {
	type portInfo2 struct {
		name, monitor, description *uint16
		flags, reserved            uint32
	}
	enum := spoolDLL.NewProc("EnumPortsW")
	var size, count uint32
	ok, _, err := enum.Call(0, 2, 0, 0, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)))
	if ok == 0 && !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return nil, fmt.Errorf("EnumPorts: %w", err)
	}
	if size == 0 || size > 16<<20 {
		return nil, errors.New("invalid port list size")
	}
	buf := make([]byte, size)
	ok, _, err = enum.Call(0, 2, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)))
	if ok == 0 {
		return nil, fmt.Errorf("EnumPorts: %w", err)
	}
	if uintptr(count) > uintptr(len(buf))/unsafe.Sizeof(portInfo2{}) {
		return nil, errors.New("invalid port list")
	}
	ports := map[string]bool{}
	for _, p := range unsafe.Slice((*portInfo2)(unsafe.Pointer(&buf[0])), count) {
		if p.name == nil {
			continue
		}
		name := strings.ToUpper(windows.UTF16PtrToString(p.name))
		_, duplicate := ports[name]
		ports[name] = !duplicate && p.monitor != nil && strings.EqualFold(windows.UTF16PtrToString(p.monitor), "USB Monitor")
	}
	return ports, nil
}

// USB Monitor caches these associations on Windows. They may be absent
// or stale; only an exact match to a present interface is usable.
func monitorRoute(name, port, driver string) (spoolRoute, error) {
	r := spoolRoute{name: name, port: port, driver: driver}
	if !usbMonitorPort.MatchString(port) {
		return r, nil
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Print\Monitors\USB Monitor\Ports\`+port, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return r, nil
	}
	if err != nil {
		return r, fmt.Errorf("read USB Monitor association: %w", err)
	}
	defer k.Close()
	for field, dest := range map[string]*string{"Device Path": &r.path, "Device Id": &r.deviceID} {
		value, _, err := k.GetStringValue(field)
		if err == nil {
			*dest = value
		} else if !errors.Is(err, registry.ErrNotExist) {
			return r, err
		}
	}
	return r, nil
}

// Read the cached USB Monitor port number of a present PnP interface.
// This opens only an existing registry key, never the USB device.
func interfacePort(path string) (string, error) {
	const openExisting = 1 // RegDisposition_OpenExisting
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	var k registry.Key
	rc, _, _ := modCfgMgr32.NewProc("CM_Open_Device_Interface_KeyW").Call(
		uintptr(unsafe.Pointer(ptr)), registry.QUERY_VALUE, openExisting, uintptr(unsafe.Pointer(&k)), 0)
	switch windows.CONFIGRET(rc) {
	case windows.CR_NO_SUCH_REGISTRY_KEY, windows.CR_NO_SUCH_VALUE:
		return "", nil
	case windows.CR_SUCCESS:
	default:
		return "", fmt.Errorf("read USB printer interface metadata: CfgMgr error 0x%x", rc)
	}
	defer k.Close()
	number, kind, err := k.GetIntegerValue("Port Number")
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if kind != registry.DWORD || number == 0 {
		return "", nil
	}
	return fmt.Sprintf("USB%03d", number), nil
}
