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
		return queues
	}
	models := make([]string, 0, len(devices))
	for _, device := range devices {
		if model := model1284(device.ID1284); model != "" {
			models = append(models, model)
		}
	}
	if len(models) == 0 {
		return queues
	}
	matched := matchQueueNames(queues, models)
	if len(matched) == 0 {
		return queues
	}
	return matched
}

// interactiveQueueChoices presents the physical printer model while retaining the
// exact Windows queue name that the spooler backend must open.
func interactiveQueueChoices() []setupQueueChoice {
	queues, err := installedQueues()
	if err != nil {
		return nil
	}
	devices, err := listUSBPrinters()
	if err != nil {
		return queueChoicesFromNames(queues)
	}
	models := make([]string, 0, len(devices))
	for _, device := range devices {
		if model := model1284(device.ID1284); model != "" {
			models = append(models, model)
		}
	}
	choices := make([]setupQueueChoice, 0, len(queues))
	for _, queue := range queues {
		display := "Windows printer"
		for _, model := range models {
			if queueMatchesModel(queue, model) {
				display = model
				break
			}
		}
		choices = append(choices, setupQueueChoice{Display: display, Queue: queue})
	}
	return choices
}

func queueChoicesFromNames(names []string) []setupQueueChoice {
	choices := make([]setupQueueChoice, 0, len(names))
	for _, name := range names {
		choices = append(choices, setupQueueChoice{Display: name, Queue: name})
	}
	return choices
}

func interactiveUSBChoices() []setupQueueChoice {
	devices, err := listUSBPrinters()
	if err != nil {
		return nil
	}
	choices := make([]setupQueueChoice, 0, len(devices))
	for _, device := range devices {
		display := model1284(device.ID1284)
		if display == "" {
			display = device.Key
		}
		if display != "" {
			choices = append(choices, setupQueueChoice{Display: display, Queue: device.Key})
		}
	}
	return choices
}
