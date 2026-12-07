package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/archivestore"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

type submitActionWorkReportArgs struct {
	WorkOrderID               string                     `json:"work_order_id"`
	ExpectedWorkOrderRevision *uint64                    `json:"expected_work_order_revision"`
	ExpectedReportRevision    *uint64                    `json:"expected_report_revision"`
	IdempotencyKey            string                     `json:"idempotency_key"`
	Schema                    string                     `json:"schema"`
	CompletionState           string                     `json:"completion_state"`
	Summary                   string                     `json:"summary"`
	Changes                   []WorkReportChange         `json:"changes"`
	EvidenceRefs              []string                   `json:"evidence_refs"`
	DecisionRequests          []string                   `json:"decision_requests"`
	FollowUps                 []string                   `json:"follow_ups"`
	Result                    json.RawMessage            `json:"result"`
	ResultRef                 *actionResultSubmissionRef `json:"result_ref"`
	// ReviewDecision 是这一步作为评审者给出的结论：accept / changes。
	// 不是评审就留空。
	ReviewDecision string `json:"review_decision"`
}

type actionResultSubmissionRef struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

func (a *App) submitActionWorkReport(
	ctx context.Context,
	identity actionIdentity,
	raw json.RawMessage,
) (any, error) {
	if identity.role != wire.ActionRoleWorker {
		return nil, errActionSessionIdentity
	}
	var args submitActionWorkReportArgs
	if err := decodeActionArguments(raw, &args); err != nil {
		return nil, actionError("invalid_arguments", "报告参数必须是单个严格 JSON 对象")
	}
	if args.WorkOrderID != identity.order.ID {
		return nil, actionError("identity_mismatch", "work_order_id 与当前 worker 会话不匹配")
	}
	expectedWorkOrderRevision := identity.order.Revision
	if args.ExpectedWorkOrderRevision != nil {
		expectedWorkOrderRevision = *args.ExpectedWorkOrderRevision
	}
	var expectedReportRevision uint64
	if args.ExpectedReportRevision != nil {
		expectedReportRevision = *args.ExpectedReportRevision
	} else if current, found, err := a.actionRuntime.GetLatestWorkReport(
		ctx, identity.owner, identity.order.ID, identity.order.Attempt,
	); err != nil {
		return nil, err
	} else if found {
		expectedReportRevision = current.Revision
	}
	if args.Schema != identity.order.ResultSchema {
		return nil, actionError("invalid_arguments", "schema 与 WorkOrder 声明不一致")
	}
	// MCP Schema 允许四个集合省略；运行时落库则用 nil / [] 区分「调用方没给」与「明确为空」。
	// 两边此前互相矛盾：模型只要少传一个空数组，就会掉到含糊的
	// `invalid action runtime object`。工具入口把省略统一成空集合，让可选字段真的可选。
	if args.Changes == nil {
		args.Changes = []WorkReportChange{}
	}
	if args.EvidenceRefs == nil {
		args.EvidenceRefs = []string{}
	}
	if args.DecisionRequests == nil {
		args.DecisionRequests = []string{}
	}
	if args.FollowUps == nil {
		args.FollowUps = []string{}
	}
	if !identity.order.ResultDeclared && identity.order.ResultSchema == WorkReportSchemaV1 {
		if len(args.Result) != 0 {
			return nil, actionError("invalid_arguments", "kite.work-report.v1 不接受 result 字段")
		}
	} else {
		if len(args.Result) != 0 && args.ResultRef != nil {
			return nil, actionError("invalid_arguments", "result 与 result_ref 不得同时提交")
		}
		if len(args.Result) == 0 && args.ResultRef == nil {
			if identity.order.ResultRequired {
				return nil, actionError("result_required", "当前 WorkOrder 要求提交结构化 result")
			}
		} else if len(args.Result) != 0 {
			ref, err := a.persistStructuredResult(ctx, identity, args.Schema, args.Result)
			if err != nil {
				return nil, err
			}
			args.Result, _ = json.Marshal(ref)
		} else {
			ref, err := a.structuredResultRefForSubmission(identity, args.Schema, *args.ResultRef)
			if err != nil {
				return nil, err
			}
			if err := a.verifyStructuredResult(ctx, ref); err != nil {
				return nil, err
			}
			args.Result, _ = json.Marshal(ref)
		}
	}
	if err := a.guardActionWorkReport(identity, &args); err != nil {
		return nil, err
	}
	report, event, created, err := a.actionRuntime.SubmitWorkReport(
		ctx,
		WorkReport{
			Owner: identity.owner, ProjectID: identity.project.ID,
			WorkOrderID: identity.order.ID, Attempt: identity.order.Attempt,
			SessionID: identity.session.ID, Schema: args.Schema,
			CompletionState: args.CompletionState, Summary: args.Summary,
			ReviewDecision: args.ReviewDecision,
			Result:         args.Result,
			Changes:        args.Changes, EvidenceRefs: args.EvidenceRefs,
			DecisionRequests: args.DecisionRequests, FollowUps: args.FollowUps,
			IdempotencyKey: args.IdempotencyKey,
		},
		expectedWorkOrderRevision,
		expectedReportRevision,
	)
	if err != nil {
		return nil, err
	}
	a.reportGuard.clear(reportGuardAttemptKey(identity.order.ID, identity.order.Attempt))
	if created {
		a.notifyActionInbox(event)
	}
	order, found, err := a.actionRuntime.GetWorkOrder(
		ctx, identity.owner, identity.order.ID,
	)
	if err != nil || !found {
		if err == nil {
			err = errActionRuntimeNotFound
		}
		return nil, err
	}
	return map[string]any{
		"report": report, "workOrder": order, "inboxEvent": event, "created": created,
	}, nil
}

func (a *App) structuredResultMaxBytes() int64 {
	return wire.DefaultActionResultMaxBytes
}

func compactStructuredResult(raw json.RawMessage) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, actionError("invalid_result", "result 必须是合法 JSON 对象")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return nil, actionError("invalid_result", "result 必须是合法 JSON 对象")
	}
	return compact.Bytes(), nil
}

func (a *App) persistStructuredResult(
	ctx context.Context,
	identity actionIdentity,
	schema string,
	raw json.RawMessage,
) (StructuredResultRef, error) {
	if a.archiveStore == nil || a.archiveStore.Backend() == "noop" {
		return StructuredResultRef{}, actionError("result_store_unavailable", "结构化结果对象存储不可用")
	}
	body, err := compactStructuredResult(raw)
	if err != nil {
		return StructuredResultRef{}, err
	}
	if int64(len(body)) > a.structuredResultMaxBytes() {
		return StructuredResultRef{}, actionError("result_too_large", "结构化结果超过部署防御上限")
	}
	digest := sha256.Sum256(body)
	sha := hex.EncodeToString(digest[:])
	key := structuredResultStorageKey(identity.owner, identity.order.ID, identity.order.Attempt, sha)
	if err := a.archiveStore.Put(ctx, key, body, wire.ActionResultContentType); err != nil {
		return StructuredResultRef{}, actionError("result_store_unavailable", "结构化结果写入对象存储失败")
	}
	ref := StructuredResultRef{
		Schema: schema, StorageRef: "archive://" + key,
		SHA256: sha, SizeBytes: int64(len(body)),
	}
	if err := a.verifyStructuredResult(ctx, ref); err != nil {
		return StructuredResultRef{}, err
	}
	return ref, nil
}

func structuredResultStorageKey(owner, workOrderID string, attempt uint32, sha string) string {
	return archivestore.UserKey(
		archiveUserID(owner), "action-results", workOrderID,
		fmt.Sprintf("%d", attempt), sha+".json",
	)
}

func (a *App) structuredResultRefForSubmission(
	identity actionIdentity,
	schema string,
	submission actionResultSubmissionRef,
) (StructuredResultRef, error) {
	digest, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(submission.SHA256)))
	if submission.SizeBytes > a.structuredResultMaxBytes() {
		return StructuredResultRef{}, actionError("result_too_large", "结构化结果超过部署防御上限")
	}
	if err != nil || len(digest) != sha256.Size || submission.SizeBytes <= 0 {
		return StructuredResultRef{}, actionError("invalid_result_ref", "result_ref 的 sha256/size 无效")
	}
	sha := hex.EncodeToString(digest)
	return StructuredResultRef{
		Schema: schema,
		StorageRef: "archive://" + structuredResultStorageKey(
			identity.owner, identity.order.ID, identity.order.Attempt, sha,
		),
		SHA256: sha, SizeBytes: submission.SizeBytes,
	}, nil
}

// stagedStructuredResult 是一份校验过的结构化结果的可重读句柄。
//
// 它不再必须是临时文件。2026-09-10 实际运行验证：relay 镜像是 scratch、根本没有 /tmp，
// os.CreateTemp 一律失败，于是凡是声明了结果契约的委托跑完就卡在「结构化结果暂存不可用」，
// 一条都收不了尾（项目管理应用两条规划委托都停在 reported）。临时目录能用就仍走文件（大结果不占内存）；
// 不能用就按上限读进内存兜底，sha256 / size / JSON 形状校验一样做——「暂存」是实现细节，
// 不该成为整条委托链的单点。
type stagedStructuredResult interface {
	io.ReadSeeker
	io.Closer
}

// memoryStagedResult 是内存兜底：整份结果在 bytes.Reader 里，Close 是空操作。
type memoryStagedResult struct{ *bytes.Reader }

func (memoryStagedResult) Close() error { return nil }

// structuredResultMemoryStageMaxBytes 是内存兜底的上限。临时目录不可用时超过它就如实拒绝
// （result_store_unavailable），而不是把一份 64 MiB 的结果整个塞进堆里。var 而非 const：用例要把它压小。
var structuredResultMemoryStageMaxBytes int64 = 16 << 20

// tempDirUnavailableWarnOnce 让「临时目录不可写」只在日志里喊一次：它是部署形态问题，
// 每份结果都喊一遍只会把真正的信号淹掉。启动自检（probeTempDir）会在第一时间报 error。
var tempDirUnavailableWarnOnce sync.Once

func (a *App) verifyStructuredResult(ctx context.Context, ref StructuredResultRef) error {
	stage, cleanup, err := a.stageStructuredResult(ctx, ref)
	if cleanup != nil {
		defer cleanup()
	}
	if stage != nil {
		_ = stage.Close()
	}
	return err
}

func (a *App) stageStructuredResult(
	ctx context.Context,
	ref StructuredResultRef,
) (stagedStructuredResult, func(), error) {
	if a.archiveStore == nil || a.archiveStore.Backend() == "noop" ||
		!strings.HasPrefix(ref.StorageRef, "archive://") {
		return nil, nil, actionError("result_store_unavailable", "结构化结果对象存储不可用")
	}
	key := strings.TrimPrefix(ref.StorageRef, "archive://")
	var reader io.ReadCloser
	var err error
	if streaming, ok := a.archiveStore.(archiveStreamStore); ok {
		reader, err = streaming.Open(ctx, key)
	} else {
		var body []byte
		body, err = a.archiveStore.Get(ctx, key)
		if err == nil {
			reader = io.NopCloser(bytes.NewReader(body))
		}
	}
	if err != nil {
		return nil, nil, actionError("result_store_unavailable", "结构化结果读取对象存储失败")
	}
	defer reader.Close()
	limit := a.structuredResultMaxBytes()
	file, tmpErr := os.CreateTemp("", "kite-action-result-*")
	if tmpErr != nil {
		tempDirUnavailableWarnOnce.Do(func() {
			if a.log != nil {
				a.log.Error("relay: 临时目录不可写，结构化结果改走内存兜底；给镜像 /tmp 或把 TMPDIR 指到可写目录",
					zap.String("tmpdir", os.TempDir()), zap.Error(tmpErr))
			}
		})
		if ref.SizeBytes > structuredResultMemoryStageMaxBytes {
			return nil, nil, actionError("result_store_unavailable",
				"结构化结果暂存不可用：临时目录不可写，且结果超过内存兜底上限")
		}
		var buf bytes.Buffer
		if err := copyAndVerifyStructuredResult(
			reader, &buf, ref, min(limit, structuredResultMemoryStageMaxBytes),
		); err != nil {
			return nil, nil, err
		}
		if !validStructuredResultStream(bytes.NewReader(buf.Bytes())) {
			return nil, nil, actionError("result_integrity_failed", "结构化结果不是合法 JSON 对象")
		}
		return memoryStagedResult{bytes.NewReader(buf.Bytes())}, func() {}, nil
	}
	cleanup := func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}
	if err := copyAndVerifyStructuredResult(reader, file, ref, limit); err != nil {
		cleanup()
		return nil, nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil || !validStructuredResultStream(file) {
		cleanup()
		return nil, nil, actionError("result_integrity_failed", "结构化结果不是合法 JSON 对象")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, nil, actionError("result_store_unavailable", "结构化结果暂存不可读")
	}
	return file, cleanup, nil
}

// copyAndVerifyStructuredResult 把结果流复制进 sink，同时核 size 与 sha256——文件与内存两条路
// 共用这一份校验，不给两处各写一遍留下分叉的机会。
func copyAndVerifyStructuredResult(
	reader io.Reader, sink io.Writer, ref StructuredResultRef, limit int64,
) error {
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(sink, hash), io.LimitReader(reader, limit+1))
	if copyErr != nil || written != ref.SizeBytes || written > limit ||
		hex.EncodeToString(hash.Sum(nil)) != ref.SHA256 {
		return actionError("result_integrity_failed", "结构化结果 sha256/size 校验失败")
	}
	return nil
}

func validStructuredResultStream(reader io.Reader) bool {
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') || !consumeStructuredJSONContainer(decoder, '}') {
		return false
	}
	_, err = decoder.Token()
	return err == io.EOF
}

func consumeStructuredJSONContainer(decoder *json.Decoder, closing json.Delim) bool {
	for decoder.More() {
		if closing == '}' {
			key, err := decoder.Token()
			if err != nil {
				return false
			}
			if _, ok := key.(string); !ok {
				return false
			}
		}
		value, err := decoder.Token()
		if err != nil {
			return false
		}
		if delim, ok := value.(json.Delim); ok {
			switch delim {
			case '{':
				if !consumeStructuredJSONContainer(decoder, '}') {
					return false
				}
			case '[':
				if !consumeStructuredJSONContainer(decoder, ']') {
					return false
				}
			default:
				return false
			}
		}
	}
	end, err := decoder.Token()
	return err == nil && end == closing
}

type readActionInboxArgs struct {
	AfterSeq     uint64 `json:"after_seq"`
	IncludeAcked bool   `json:"include_acked"`
	Limit        int    `json:"limit"`
}

type actionInboxItem struct {
	Event DecisionInboxEvent `json:"event"`
}

func (a *App) readActionInbox(
	ctx context.Context,
	identity actionIdentity,
	raw json.RawMessage,
) (any, error) {
	if identity.role != wire.ActionRoleOrchestrator {
		return nil, errActionSessionIdentity
	}
	var args readActionInboxArgs
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if err := decodeActionArguments(raw, &args); err != nil {
		return nil, actionError("invalid_arguments", "收件箱参数必须是单个严格 JSON 对象")
	}
	if args.Limit < 0 || args.Limit > 32 {
		return nil, actionError("invalid_arguments", "收件箱单次 limit 必须在 1..32，省略时取 32")
	}
	if args.Limit == 0 {
		args.Limit = 32
	}
	return a.loadActionInbox(
		ctx, identity.owner, identity.project.ID,
		args.AfterSeq, args.IncludeAcked, args.Limit,
	)
}

type requestActionDecisionArgs struct {
	Question string   `json:"question"`
	Options  []string `json:"options"`
	// AnswerKind 可空。给 `workspace` 时界面弹目录选择器让用户选，而不是让人把路径敲进聊天框
	// 参数解析是 DisallowUnknownFields，所以这个字段必须显式认。
	AnswerKind     string `json:"answer_kind,omitempty"`
	IdempotencyKey string `json:"idempotency_key"`
}

// normalizeDecisionAnswerKind 只认已经实现了控件的那几种。
// 认不出来的一律当空——**宁可退回普通选项按钮，也不给用户一个渲染不出来的问题**。
func normalizeDecisionAnswerKind(kind string) string {
	if strings.TrimSpace(kind) == DecisionAnswerKindWorkspace {
		return DecisionAnswerKindWorkspace
	}
	return ""
}

// DecisionAnswerKindWorkspace：这个问题要用目录选择器来答。
const DecisionAnswerKindWorkspace = "workspace"

func (a *App) requestActionDecision(
	ctx context.Context,
	identity actionIdentity,
	raw json.RawMessage,
	orchestrator bool,
) (any, error) {
	if orchestrator && identity.role != wire.ActionRoleOrchestrator {
		return nil, errActionSessionIdentity
	}
	if !orchestrator && identity.role != wire.ActionRoleWorker {
		return nil, errActionSessionIdentity
	}
	var args requestActionDecisionArgs
	if err := decodeActionArguments(raw, &args); err != nil {
		return nil, actionError("invalid_arguments", "待决策参数必须是单个严格 JSON 对象")
	}
	request := ActionDecisionRequest{
		Owner: identity.owner, ProjectID: identity.project.ID,
		SessionID: identity.session.ID, Question: args.Question,
		Options: args.Options, AnswerKind: normalizeDecisionAnswerKind(args.AnswerKind),
		IdempotencyKey: args.IdempotencyKey,
		Now:            time.Now().UTC(),
	}
	if identity.role == wire.ActionRoleWorker {
		request.WorkOrderID = identity.order.ID
		request.Attempt = identity.order.Attempt
	}
	project, event, created, err := a.actionRuntime.RequestDecision(ctx, request)
	if err != nil {
		return nil, err
	}
	if created {
		a.notifyActionInbox(event)
	}
	a.notifyActionDecisionRequested(identity, project, event)
	return map[string]any{
		"project": project, "inboxEvent": event, "created": created,
	}, nil
}

// notifyActionDecisionRequested 把「领队在等人拍板」送出行动收件箱。
//
// 🔴 收件箱唤醒只叫得动 relay 进程里其它领队会话的长轮询，用户那边一个字都收不到——项目就
// 这么停在等决策上，没人知道它在等谁。只有领队面向**人**提问（工单归属为空）才走这条路；
// worker→领队的内部提问是机器之间的事，推给用户只会变成噪音。
func (a *App) notifyActionDecisionRequested(
	identity actionIdentity,
	project ActionProject,
	event DecisionInboxEvent,
) {
	if identity.role != wire.ActionRoleOrchestrator || event.WorkOrderID != "" || event.ID == "" {
		return
	}
	a.emitDecisionAttention(identity.owner, event, attentionEmission{
		accountID: identity.owner,
		session:   identity.session,
		kind:      AttentionDecision,
		notifType: notify.TypeActionDecisionRequested,
		// 用收件箱事件 id 作去重锚：同一条决策重放（工具重试 / relay 重启）只提醒一次。
		eventID:         event.ID,
		actionProjectID: project.ID,
		actionTitle:     project.Title,
	})
}
