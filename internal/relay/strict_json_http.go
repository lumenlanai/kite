package relay

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

func decodeStrictJSONBody(c *gin.Context, maxBytes int64, dst any) error {
	return ext.DecodeStrictJSONBody(c, maxBytes, dst)
}

func writeStrictBodyError(c *gin.Context, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "body_too_large"})
		return
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body"})
}

// decodeUniqueJSONBody is decodeStrictJSONBody for requests where a repeated
// field must be refused rather than resolved to one of its values.
func decodeUniqueJSONBody(c *gin.Context, maxBytes int64, dst any) error {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes))
	if err != nil {
		return err
	}
	defer clear(raw)
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return errors.New("an object is required")
	}
	seen := make(map[string]bool)
	for decoder.More() {
		name, err := decoder.Token()
		key, _ := name.(string)
		// Field names match without regard to case.
		if err != nil || seen[strings.ToLower(key)] {
			return errors.New("repeated field")
		}
		seen[strings.ToLower(key)] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	return decodeStrictJSONBody(c, maxBytes, dst)
}
