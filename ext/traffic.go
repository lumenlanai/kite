package ext

type TrafficUsageRow struct {
	Period    string
	SessionID string
	AccountID string
	MachineID string
	Down      int64
	Up        int64
}
