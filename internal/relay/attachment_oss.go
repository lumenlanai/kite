package relay

import (
	"context"
	"fmt"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// Stage application-owned attachments with the same ownership and cleanup as file transfers.
func (a *App) stageAttachmentOSS(parent context.Context, owner, mime string, data []byte) (string, error) {
	if len(data) > maxFileXferBytes {
		return "", fmt.Errorf("file_transfer_too_large")
	}
	ctx, cancel := context.WithTimeout(parent, wire.FileTransferTimeout)
	defer cancel()
	mode, ref, _ := a.mintFileReadXferSlot(owner, mime, "", true, ext.TeamFileWorkspace)
	if mode != wire.FileModePresigned {
		return "", fmt.Errorf("file_transfer_unavailable")
	}
	key := fileXferKey(archiveUserID(owner), ref)
	if err := a.archiveStore.Put(ctx, key, data, mime); err != nil {
		return "", fmt.Errorf("file_transfer_unavailable")
	}
	if err := a.completeFileTransfer(ctx, key, ref); err != nil {
		return "", fmt.Errorf("file_transfer_unavailable")
	}
	url, err := a.fileXferGetURL(ctx, key, ext.TeamFileWorkspace)
	if err != nil || url == "" {
		return "", fmt.Errorf("file_transfer_unavailable")
	}
	return url, nil
}
