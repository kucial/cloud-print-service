//go:build windows

package main

// autoDiscoveredQueueNames selects queues related to attached USB printers.
// With one installed queue it is unambiguous and is selected directly.
func autoDiscoveredQueueNames() []string {
	queues, err := installedQueues()
	if err != nil || len(queues) <= 1 {
		return queues
	}
	devices, err := listUSBPrinters()
	if err != nil {
		return nil
	}
	models := make([]string, 0, len(devices))
	for _, device := range devices {
		if model := model1284(device.ID1284); model != "" {
			models = append(models, model)
		}
	}
	return matchQueueNames(queues, models)
}
