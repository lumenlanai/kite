package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/lumenlanai/kite/internal/acp"
)

// ACP option values are opaque and must be sent back without normalization.
type dshConfigChoice struct {
	Group   string            `json:"group,omitempty"`
	Value   string            `json:"value"`
	Name    string            `json:"name"`
	Options []dshConfigChoice `json:"options"`
}
type dshConfigOption struct {
	ID           string            `json:"id"`
	Category     string            `json:"category,omitempty"`
	CurrentValue string            `json:"currentValue"`
	Options      []dshConfigChoice `json:"options"`
	WireID       string            `json:"-"`
}
type dshConfigResult struct {
	SessionID     string            `json:"sessionId"`
	ConfigOptions []dshConfigOption `json:"configOptions"`
}

func dshConfigValues(options []dshConfigOption, id string) []string {
	var values []string
	var walk func([]dshConfigChoice)
	walk = func(choices []dshConfigChoice) {
		for _, choice := range choices {
			if len(choice.Options) > 0 {
				walk(choice.Options)
			} else if choice.Value != "" && !slices.Contains(values, choice.Value) {
				values = append(values, choice.Value)
			}
		}
	}
	for _, option := range options {
		if option.ID == id {
			walk(option.Options)
		}
	}
	return values
}

var errDSHConfigUnconfirmed = errors.New("dsh: config was not confirmed")

type dshConfigCaller interface {
	Call(context.Context, string, any, any) error
}

func setDSHConfigOption(ctx context.Context, peer dshConfigCaller, sessionID, id, value string, isDSH bool) ([]dshConfigOption, error) {
	if isDSH && !dshWireOptionKnown(id) {
		return nil, errors.New("dsh: unsupported config option")
	}
	var result dshConfigResult
	if err := peer.Call(ctx, "session/set_config_option", map[string]any{"sessionId": sessionID, "configId": id, "value": value}, &result); err != nil {
		if errors.Is(err, acp.ErrClosed) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, os.ErrClosed) {
			return nil, errDSHClosed
		}
		var rpcErr *acp.Error
		if errors.As(err, &rpcErr) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", errDSHConfigUnconfirmed, err)
	}
	for _, option := range result.ConfigOptions {
		if option.ID == id && option.CurrentValue == value {
			return result.ConfigOptions, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", errDSHConfigUnconfirmed, id)
}

func dshRawConfigValue(options []dshConfigOption, id, value string) (string, bool) {
	for _, option := range options {
		if option.ID != id {
			continue
		}
		if len(option.Options) == 0 && option.CurrentValue == value {
			return value, true
		}
		if slices.Contains(dshConfigValues(options, id), value) {
			return value, true
		}
	}
	return "", false
}

func runtimeSafeCatalogValues(values []string) []string {
	guard := secretEgressGuard()
	if !guard.Active() {
		return values
	}
	safe := make([]string, 0, len(values))
	for _, value := range values {
		if _, hits := guard.String(value); hits == 0 {
			safe = append(safe, value)
		}
	}
	return safe
}
