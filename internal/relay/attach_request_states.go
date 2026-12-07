package relay

import "github.com/lumenlanai/kite/ext"

// AttachReqStateApproved 已批准（终态；接入建立/grant 装入）。
const AttachReqStateApproved = ext.AttachReqStateApproved

// AttachReqStateRejected 已拒绝（终态）。
const AttachReqStateRejected = ext.AttachReqStateRejected

// AttachReqStateExpired 已过期（终态；TTL 到期自动失效，-A 语义）。
const AttachReqStateExpired = ext.AttachReqStateExpired

// AttachReqStatePending 待审批（唯一非终态）。
const AttachReqStatePending = ext.AttachReqStatePending
