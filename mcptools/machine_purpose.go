package sessiontools

// IsPurposeTool reports whether name is one of the machine-purpose tools.
func IsPurposeTool(name string) bool {
	switch name {
	case "kite_list_machine_purposes", "kite_create_machine_purpose", "kite_update_machine_purpose", "kite_delete_machine_purpose", "kite_set_machine_purposes":
		return true
	default:
		return false
	}
}
