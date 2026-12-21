//go:build !windows

package main

func autoDiscoveredQueueNames() []string { return []string{} }

func interactiveQueueChoices() []setupQueueChoice { return nil }

func interactiveUSBChoices() []setupQueueChoice { return nil }
