package relay

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

var (
	errGroupMemberRequired = errors.New("not_group_member")
	errGroupOwnerRequired  = errors.New("not_group_owner")
	errGroupMinMembers     = errors.New("group_members_too_few")
	errGroupMaxMembers     = errors.New("group_members_too_many")
	errGroupSession        = errors.New("group_session_unavailable")
	errGroupTopicNotOpen   = errors.New("topic_not_open")
	errGroupTopicOpen      = errors.New("topic_already_open")
	errGroupTopicLimit     = errors.New("topic_limit_reached")
	errGroupPendingAsk     = errors.New("no_pending_ask")
	errGroupMinutesMissing = errors.New("minutes_missing")
	errGroupFilePath       = errors.New("doc_path_invalid")
	errGroupFilesFull      = errors.New("group_files_full")
	errGroupInviteDenied   = errors.New("group_invite_not_allowed")
)

func groupErrorCode(err error) (int, string) {
	switch {
	case errors.Is(err, errGroupNotFound), errors.Is(err, ext.ErrPlanNotFound), errors.Is(err, errDocNotFound):
		if errors.Is(err, ext.ErrPlanNotFound) {
			return http.StatusNotFound, "plan_not_found"
		}
		return http.StatusNotFound, err.Error()
	case errors.Is(err, errGroupMemberRequired), errors.Is(err, errGroupOwnerRequired),
		errors.Is(err, ext.ErrGroupAccessDenied), errors.Is(err, errGroupInviteDenied):
		return http.StatusForbidden, err.Error()
	case errors.Is(err, errGroupTopicOpen), errors.Is(err, errGroupTopicNotOpen), errors.Is(err, errGroupTopicLimit),
		errors.Is(err, errGroupPendingAsk), errors.Is(err, errGroupSession), errors.Is(err, errGroupMinutesMissing),
		errors.Is(err, errGroupFilesFull):
		return http.StatusConflict, err.Error()
	case errors.Is(err, errInvalidArguments), errors.Is(err, errGroupFilePath), errors.Is(err, errGroupMinMembers),
		errors.Is(err, errGroupMaxMembers), errors.Is(err, errDocTooLarge), errors.Is(err, errSecretLikeInDoc):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, errObjectStoreUnavailable):
		return http.StatusServiceUnavailable, "object_store_unavailable"
	default:
		return http.StatusInternalServerError, "internal_error"
	}
}

func groupHTTPError(c *gin.Context, err error) {
	var conflict *ext.PlanConflict
	if errors.As(err, &conflict) {
		c.JSON(http.StatusConflict, gin.H{"error": "conflict", "latestVersion": conflict.Latest})
		return
	}
	code, name := groupErrorCode(err)
	c.JSON(code, gin.H{"error": name})
}
