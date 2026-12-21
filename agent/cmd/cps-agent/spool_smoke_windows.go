//go:build windows && cps_smoke

package main

// CI only. Ignore every installed printer except the unique loopback queue
// created by agent-windows-smoke.ps1, including when checking the binding.
func resolveLocalRoutes(routes []spoolRoute) ([]spoolBinding, error) {
	const path = `\\?\usb#vid_0000&pid_0000#smoke#{28d78fad-5a12-11d1-ae5b-0000f803a8c2}`
	for _, r := range routes {
		if r.name == "cps-smoke-vprint" && r.port == "cps-smoke-vprint-port" {
			r.port, r.path, r.driver = "USB001", path, "ZDesigner GK888t"
			return bindSpoolRoutes([]spoolRoute{r}, []string{path}), nil
		}
	}
	return nil, nil
}
