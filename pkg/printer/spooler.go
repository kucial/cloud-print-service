package printer

// SpoolerStatus describes a Windows queue observation, never physical output.
type SpoolerStatus string

const (
	SpoolQueued      SpoolerStatus = "queued"
	SpoolSpooling    SpoolerStatus = "spooling"
	SpoolPrinting    SpoolerStatus = "printing"
	SpoolPaused      SpoolerStatus = "paused"
	SpoolPaperOut    SpoolerStatus = "paper_out"
	SpoolOffline     SpoolerStatus = "offline"
	SpoolError       SpoolerStatus = "error"
	SpoolDeleting    SpoolerStatus = "deleting"
	SpoolDeleted     SpoolerStatus = "deleted"
	SpoolCompleted   SpoolerStatus = "completed"
	SpoolRemoved     SpoolerStatus = "removed"
	SpoolUnavailable SpoolerStatus = "unavailable"
)

func (s SpoolerStatus) Final() bool {
	return s == SpoolDeleted || s == SpoolCompleted || s == SpoolRemoved
}

func (s SpoolerStatus) Valid() bool {
	switch s {
	case SpoolQueued, SpoolSpooling, SpoolPrinting, SpoolPaused, SpoolPaperOut,
		SpoolOffline, SpoolError, SpoolDeleting, SpoolUnavailable:
		return true
	}
	return s.Final()
}
