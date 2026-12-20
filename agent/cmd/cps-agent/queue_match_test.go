package main

import "testing"

func TestMatchQueueNamesUsesDiscoveredModel(t *testing.T) {
	got := matchQueueNames([]string{"Office Printer", "ZDesigner GK888t", "PDF Writer"}, []string{"GK888t (EPL)-200dpi"})
	if len(got) != 1 || got[0] != "ZDesigner GK888t" {
		t.Fatalf("matched queues = %#v", got)
	}
}

func TestMatchQueueNamesKeepsSingleQueue(t *testing.T) {
	got := matchQueueNames([]string{"ZDesigner GK888t"}, nil)
	if len(got) != 1 || got[0] != "ZDesigner GK888t" {
		t.Fatalf("single queue = %#v", got)
	}
}
