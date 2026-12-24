package wire

const WorkspaceMemlockBytes int64 = 8 << 20

// ContainerSnapshotUploadExists is the upload result when storage already holds an
// object under this sequence number.
const ContainerSnapshotUploadExists = "snapshot_upload_exists"
