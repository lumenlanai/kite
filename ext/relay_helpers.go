package ext

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/lib/configenv"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

func ConcurrentIsUnlimited(maxConcurrent int) bool { return maxConcurrent == -1 }

func Nosniff() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Next()
	}
}

func WriteTeamAuthError(c *gin.Context, status int, code string) {
	c.AbortWithStatusJSON(status, gin.H{"code": code})
}

func ClampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func ToDelegationEvent(t DelegatedTask) wire.DelegationEvent {
	return wire.DelegationEvent{
		ID: t.ID, OriginKind: t.OriginKind, OriginID: t.OriginID,
		TargetMachine: t.TargetMachine, TargetAgent: t.TargetAgent, Action: t.Action,
		Mode: t.Mode, Summary: t.Summary, Status: t.Status, Result: t.Result, Error: t.Error,
		SessionID: t.SessionID, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}
}

func CloneKeyVersion(v *wire.AgentKeyVersion) *wire.AgentKeyVersion {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

func EncodeCursor(key int64, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(key, 10) + ":" + id))
}

func RejectInvalidPageCursor(c *gin.Context) {
	c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
}

func DenyNonWebLogin(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "user_identity_required"})
}

func DecodeStrictJSONBody(c *gin.Context, maxBytes int64, dst any) error {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func OrDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func StableLockStripe(key string) uint8 {
	var hash uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		hash ^= uint32(key[i])
		hash *= 16777619
	}
	return uint8(hash % 128)
}

func AccessAttachRef(requestID string) string { return AttachDecisionPrefix + requestID }

func IsDSHVendor(vendorOrAgent string) bool {
	return wire.VendorOf(vendorOrAgent) == DSHVendor
}

func IsAgentKeyDecision(id string) bool { return strings.HasPrefix(id, AgentKeyDecisionPrefix) }

func SaRenewUntil(ctx context.Context, name string, ttl time.Duration, renew func(context.Context) error) error {
	failures := make(chan error, 1)
	stop, err := schedule.StartRenewer(ctx, name, ttl, ttl/3, func(ctx context.Context) error {
		err := renew(ctx)
		if err != nil {
			select {
			case failures <- err:
			default:
			}
		}
		return err
	})
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
	case err = <-failures:
	}
	stop()
	if err == nil {
		select {
		case err = <-failures:
		default:
		}
	}
	return err
}

func SplitCSV(s string) []string { return configenv.SplitCSV(s) }

const (
	AttachDecisionPrefix   = "at_"
	AgentKeyDecisionPrefix = "ak_"
	DSHVendor              = "deepseek-harness"
)

// PageDescByKey selects a page after the cursor from rows sorted by descending key and ascending ID.
func PageDescByKey[T any](sorted []T, after *CursorPos, limit int, keyOf func(T) (int64, string)) CursorPage[T] {
	start := 0
	if after != nil {
		start = sort.Search(len(sorted), func(i int) bool {
			k, id := keyOf(sorted[i])
			return k < after.Key || (k == after.Key && id > after.ID)
		})
	}
	end := start + limit
	if end > len(sorted) {
		end = len(sorted)
	}
	page := CursorPage[T]{Items: append([]T{}, sorted[start:end]...)}
	if end < len(sorted) && len(page.Items) > 0 {
		k, id := keyOf(page.Items[len(page.Items)-1])
		page.Next = EncodeCursor(k, id)
	}
	return page
}

// TruncateTerminalInboxLog bounds the detail stored or logged for a terminal event.
func TruncateTerminalInboxLog(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 1024 {
		return value[:1024]
	}
	return value
}

// CurrentTrafficPeriod returns the current monthly UTC traffic bucket.
func CurrentTrafficPeriod() string {
	return time.Now().UTC().Format("2006-01")
}
