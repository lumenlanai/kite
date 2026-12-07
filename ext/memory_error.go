package ext

// MemoryError carries the facts the relay reports for a rejected memory write.
type MemoryError struct {
	Code           string
	Field          string
	Reason         string
	Limit          int
	Length         int
	Allowed        []string
	CurrentVersion *uint64
	Cause          error `json:"-"`
}

func (e *MemoryError) Error() string {
	if e.Field != "" {
		return e.Code + ":" + e.Field
	}
	return e.Code
}

func (e *MemoryError) Unwrap() error { return e.Cause }
