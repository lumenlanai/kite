package ext

import (
	"context"
	"fmt"
	"time"
)

// FirstPartyTicket 是签出的一方委托票。AccessToken 是秘密：格式化、日志、JSON 序列化都不会输出它。
type FirstPartyTicket struct {
	AccessToken string `json:"-"`
	ExpiresAt   time.Time
	Audience    string
	Scopes      []string
	JTI         string
}

// Format 让 %v %+v %#v %s 都只输出非秘密部分。
func (t FirstPartyTicket) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "firstparty.Ticket{Audience:%q Scopes:%v JTI:%q ExpiresAt:%s AccessToken:<redacted>}",
		t.Audience, t.Scopes, t.JTI, t.ExpiresAt.UTC().Format(time.RFC3339))
}

// FirstPartyTickets issues delegated tickets for a user or a background operation.
type FirstPartyTickets interface {
	Get(ctx context.Context, owner, userAccessToken, audience string, scopes []string) (FirstPartyTicket, error)
	GetBackground(ctx context.Context, owner, audience string, scopes []string) (FirstPartyTicket, error)
	// GetOnce 换一张只用一次的本人在场票（不缓存、守调用方截止时间），外部待决的确认回写用。
	GetOnce(ctx context.Context, owner, userAccessToken, audience string, scopes []string) (FirstPartyTicket, error)
}

// AccountInternal calls the account service on behalf of the relay.
type AccountInternal interface {
	Do(context.Context, string, string, string, []byte) (int, []byte, error)
}
