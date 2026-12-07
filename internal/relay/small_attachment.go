package relay

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"path"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type smallAttachmentSlot struct {
	actor   string
	init    wire.FilePutInit
	expires time.Time
}

func (a *App) smallAttachmentTarget(actor, sessionID, machineID, root, relPath string) bool {
	if sessionID == "" || !strings.HasPrefix(relPath, ".kite-uploads/") || path.Clean(relPath) != relPath || strings.ContainsAny(relPath, "\\\x00") {
		return false
	}
	session, ok := a.sessions.Get(sessionID)
	return ok && session.MachineID == machineID && session.Workspace == root && a.sessionAccessibleTo(actor, sessionID)
}

func (a *App) mintSmallAttachment(actor string, cmd wire.FilePutInit) (string, bool) {
	if cmd.Size < 0 || cmd.Size > wire.SmallAttachmentMaxBytes || len(cmd.Digest) != 64 ||
		!a.hub.DaemonSupportsSmallAttachment(cmd.MachineID) ||
		!a.smallAttachmentTarget(actor, cmd.AttachmentSessionID, cmd.MachineID, cmd.Root, cmd.RelPath) {
		return "", false
	}
	now := time.Now()
	a.smallUploads.Range(func(key, value any) bool {
		if value.(smallAttachmentSlot).expires.Before(now) {
			a.smallUploads.Delete(key)
		}
		return true
	})
	nonce := newFileNonce()
	a.smallUploads.Store(nonce, smallAttachmentSlot{actor: actor, init: cmd, expires: now.Add(2 * time.Minute)})
	return nonce, true
}

func (a *App) consumeSmallAttachment(actor string, cmd wire.FilePutCommit) ([]byte, bool) {
	value, ok := a.smallUploads.Load(cmd.Ref)
	if !ok {
		return nil, false
	}
	slot := value.(smallAttachmentSlot)
	init := slot.init
	if slot.actor != actor || time.Now().After(slot.expires) || init.MachineID != cmd.MachineID || init.Root != cmd.Root || init.RelPath != cmd.RelPath || init.AttachmentSessionID != cmd.AttachmentSessionID || init.Digest != cmd.Digest ||
		!a.hub.DaemonSupportsSmallAttachment(cmd.MachineID) ||
		!a.smallAttachmentTarget(actor, cmd.AttachmentSessionID, cmd.MachineID, cmd.Root, cmd.RelPath) ||
		len(cmd.ContentB64) > base64.StdEncoding.EncodedLen(wire.SmallAttachmentMaxBytes) {
		return nil, false
	}
	data, err := base64.StdEncoding.DecodeString(cmd.ContentB64)
	if err != nil || int64(len(data)) != init.Size || len(data) > wire.SmallAttachmentMaxBytes {
		return nil, false
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != cmd.Digest {
		return nil, false
	}
	// CompareAndDelete ensures concurrent commits dispatch at most once.
	if !a.smallUploads.CompareAndDelete(cmd.Ref, value) {
		return nil, false
	}
	return data, true
}
