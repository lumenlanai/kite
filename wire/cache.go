package wire

// CapCachePutTagging declares support for presigned cache PUT URLs requiring
// x-oss-tagging. Missing capability keeps the uploader on untagged signatures.
const CapCachePutTagging = "file.cache-tagging.v1"
