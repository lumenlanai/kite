package ext

// NewStorageFileError preserves the public error code and optional response fields.
func NewStorageFileError(code string, fields ...map[string]any) error {
	e := &StorageFileError{Code: code}
	if len(fields) > 0 {
		e.Fields = fields[0]
	}
	return e
}

// StorageFileError carries a stable storage error code and response fields.
type StorageFileError struct {
	Code   string
	Fields map[string]any
}

func (e *StorageFileError) Error() string { return e.Code }
