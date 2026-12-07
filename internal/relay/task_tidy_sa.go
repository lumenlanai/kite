package relay

import (
	"context"
	"errors"

	"github.com/lumenlanai/kite/relay/schedule"
)

var errTidyPendingSA = errors.New("task tidy condition pending")

type sessionTidyKeySA struct {
	watch *turnDoneWatch
	id    string
}

// Waiter registry only: holds no session facts and drops every key on timeout.
var sessionTidyNotifierSA = schedule.NewNotifier[sessionTidyKeySA]("task.tidy.wait")

func saNotifySessionSA(s *SessionStore, id string) {
	sessionTidyNotifierSA.Notify(sessionTidyKeySA{&s.turnWatch, id})
}

// Turn completion is latched by WatchTurnDone; other lifecycle transitions use
// the same notifier key. inspect reads the committed in-memory session once per
// wake, with no periodic database or state query while waiting.
func waitOwnTurnSA(ctx context.Context, key sessionTidyKeySA, done <-chan struct{}, inspect func() bool) (bool, error) {
	finished := false
	err := sessionTidyNotifierSA.Wait(ctx, key, func(context.Context) (bool, error) {
		select {
		case <-done:
			finished = true
			return true, nil
		default:
		}
		return inspect(), nil
	}, 0)
	return finished, err
}
