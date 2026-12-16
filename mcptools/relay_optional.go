package sessiontools

// RelayOptionalTool reports whether the relay can disable a static tool.
func RelayOptionalTool(name string) bool {
	if IsSSHServerTool(name) || CloudServerToolScope(name) != "" || IsContainer(name) || IsDesktop(name) || IsPluginTool(name) {
		return true
	}
	switch name {
	case ListTeamPOVRequests, UpdateTeamPOVRequest, StartMachineEnrollment, GetMachineEnrollment,
		ListAccountDeletionFailures, RedeliverAccountDeletion, ListCreatorComputers, ListProjects, GetProject:
		return true
	default:
		return false
	}
}
