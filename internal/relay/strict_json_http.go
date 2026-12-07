package relay

import (
	"errors"
	"net/http"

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
