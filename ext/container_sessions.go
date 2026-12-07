package ext

import (
	"context"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// ContainerSessions handles session starts, resumption and member reservations for installed container targets.
type ContainerSessions interface {
	ContainerKeyPlan(ctx context.Context, owner, machine, vendor string, start *wire.SessionStart, kind wire.Type) (plan func() (DSHPlan, error), managed bool, err error)
	ResolveContainerMachineStart(ctx context.Context, owner string, start *ContainerStart) (context.Context, error)
	PrepareWebContainerStart(actor, srcIP, ua string, cmd *WebContainerStart, dispatch func(wire.Frame)) (bool, error)
	PrepareAgentContainerStart(ctx context.Context, caller AgentCaller, start *ContainerStart) error
	ContainerToolStart(ctx context.Context, owner, key string, start ContainerStart, dispatch func(context.Context, ContainerStart) error) (ContainerStart, bool, error)
	UsesManagedContainerChannel(ctx context.Context, owner, machine, container string) bool
	ContainerSessionActionOwner(machineID, startedBy string) (string, error)
	QueueContainerReopen(ctx context.Context, actor, sid string) (owner, channel string, pending bool, err error)
	RespondToContainerReopenError(*gin.Context, string, string, error)
	ReleaseContainerMember(ctx context.Context, m *ContainerMemberStart) error
	QueueContainerMemberRelease(m *ContainerMemberStart)
	RecordContainerStartFailure(actor, srcIP, ua string, cmd wire.SessionStart, stage string, err error) string
	DenyWebContainerStart(actor, srcIP, ua string, cmd wire.SessionStart, err error)
}

// ContainerSavedKeys supplies a key plan for containers using owner-provided keys.
type ContainerSavedKeys interface {
	ContainerSavedKeyPlan(ctx context.Context, owner, agent string) (DSHPlan, error)
}
