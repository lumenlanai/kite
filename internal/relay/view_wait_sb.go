package relay

import (
	"context"

	"github.com/lumenlanai/kite/relay/schedule"
)

type viewChangeKeySB struct {
	app       *App
	owner, id string
}

var viewChangesSB = schedule.NewNotifier[viewChangeKeySB]("sb.view.change")

func (a *App) waitViewChangeSB(ctx context.Context, owner string, prior AgentView) error {
	wait, cancel := context.WithTimeout(ctx, 2*viewCreateRetryWait)
	defer cancel()
	return viewChangesSB.Wait(wait, viewChangeKeySB{a, owner, prior.ID}, func(ctx context.Context) (bool, error) {
		current, found, err := a.views.Get(ctx, owner, prior.ID)
		return !found || !current.Occupied || current.Status != prior.Status || current.Revision != prior.Revision, err
	}, 0)
}
