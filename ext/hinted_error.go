package ext

// HintedError carries a stable tool error code and guidance for the MCP response.
type HintedError struct {
	Code string
	Hint string
}

// NewHintedError creates a tool error whose Error method returns the code.
func NewHintedError(code, hint string) error {
	return &HintedError{Code: code, Hint: hint}
}

func (e *HintedError) Error() string { return e.Code }
