package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

var storageMethods = []string{"kite_get_storage_usage", "kite_list_storage_files", "kite_read_storage_file", "kite_create_storage_folder", "kite_begin_storage_upload", "kite_finish_storage_upload", "kite_rename_storage_item", "kite_move_storage_item", "kite_preview_storage_cleanup", "kite_get_storage_cleanup", "kite_list_storage_trash", "kite_restore_storage_items", "kite_get_storage_reconciliation"}

func StorageMethodRead(method string) bool {
	switch method {
	case "kite_get_storage_usage", "kite_list_storage_files", "kite_read_storage_file", "kite_get_storage_cleanup", "kite_list_storage_trash", "kite_get_storage_reconciliation":
		return true
	}
	return false
}
func IsStorageTool(name string) bool {
	for _, m := range storageMethods {
		if m == name {
			return true
		}
	}
	return false
}
func StorageTools() []Tool {
	str := func(max int) map[string]any { return map[string]any{"type": "string", "maxLength": max} }
	integer := func(min, max int64) map[string]any {
		return map[string]any{"type": "integer", "minimum": min, "maximum": max}
	}
	selection := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind"}, "properties": map[string]any{
		"kind": map[string]any{"type": "string", "enum": []string{"custom", "action_file", "action_folder", "action_file_versions", "archive", "trash", "project_purge", "deerlight_upload"}}, "id": str(191), "actionId": str(64), "path": str(255), "versions": map[string]any{"type": "array", "minItems": 1, "maxItems": 100, "items": integer(1, 2147483647)},
	}}
	items := map[string]any{"type": "array", "minItems": 1, "maxItems": 2000, "items": selection}
	type definition struct {
		method, desc string
		props        map[string]any
		required     []string
	}
	defs := []definition{
		{"kite_get_storage_usage", "读取本人平台用量与四组、缓存、回收站和建议；complete=false 是暂时核对不了，不当成 0。不自动清理。", map[string]any{}, nil},
		{"kite_list_storage_files", coreText("tool.list_storage_files.desc"), map[string]any{"group": map[string]any{"type": "string", "enum": []string{"sessions", "action_files", "deerlight_assets", "custom", "trash"}}, "dir": str(255), "actionId": str(64), "projectId": str(64), "query": str(200), "after": str(1024), "limit": integer(1, 100), "sort": map[string]any{"type": "string", "enum": []string{"size"}}}, []string{"group"}},
		{"kite_read_storage_file", "预览文件：档案按 actionId/path/version 读取；其他用 group/id。二进制给下载路径；下载需本人登录。", map[string]any{"group": str(32), "id": str(191), "actionId": str(64), "path": str(255), "version": integer(0, 2147483647), "offset": integer(0, 5000000000), "limit": integer(1, 24576)}, []string{"group"}},
		{"kite_create_storage_folder", "在我的文件新建文件夹，同一幂等键只建一次。", map[string]any{"parentId": str(64), "name": str(255), "idempotencyKey": str(160)}, []string{"name", "idempotencyKey"}},
		{"kite_begin_storage_upload", "我的文件上传：先预占，再给15分钟不可覆盖定长PUT。单文件≤5GB，不分片。会话内 localPath 由接入程序读本地文件并直传；否则带 bytes/sha256。超额回 shortfallBytes，未知回 storage_usage_unavailable。重试用原幂等键。", map[string]any{"parentId": str(64), "name": str(255), "bytes": integer(1, 5000000000), "sha256": str(64), "mime": str(191), "localPath": str(4096), "idempotencyKey": str(160)}, []string{"idempotencyKey"}},
		{"kite_finish_storage_upload", "完成上传：核对实际对象大小和摘要，幂等提交原预占。", map[string]any{"id": str(64)}, []string{"id"}},
		{"kite_rename_storage_item", "我的文件改名：带读到的 expectedVersion，只改名称，不移动对象。", map[string]any{"id": str(64), "name": str(255), "expectedVersion": integer(1, 2147483647)}, []string{"id", "name", "expectedVersion"}},
		{"kite_move_storage_item", "我的文件移动：parentId 空是根目录；带 expectedVersion；禁止移进自己子树。", map[string]any{"id": str(64), "parentId": str(64), "expectedVersion": integer(1, 2147483647)}, []string{"id", "expectedVersion"}},
		{"kite_preview_storage_cleanup", coreText("tool.preview_storage_cleanup.desc"), map[string]any{"items": items, "mode": map[string]any{"type": "string", "enum": []string{"trash", "purge"}}, "suggestionId": str(64)}, nil},
		{"kite_get_storage_cleanup", "读取预览票及逐项执行结果；awaiting_user 不是同意。只能等用户本人确认，不能替用户作答。", map[string]any{"id": str(64)}, []string{"id"}},
		{"kite_list_storage_trash", "按页列30天回收站；action_file_versions 可按版本恢复。", map[string]any{"actionId": str(64), "after": str(1024), "limit": integer(1, 100)}, nil},
		{"kite_restore_storage_items", coreText("tool.restore_storage_items.desc"), map[string]any{"items": items, "idempotencyKey": str(160)}, []string{"items", "idempotencyKey"}},
		{"kite_get_storage_reconciliation", agenttext.T(agenttext.ZH, "tool.storage_reconciliation.desc", nil), map[string]any{}, nil},
	}
	out := []Tool{}
	for _, d := range defs {
		schema := map[string]any{"type": "object", "additionalProperties": false, "properties": d.props}
		if len(d.required) > 0 {
			schema["required"] = d.required
		}
		a := Mutating()
		if StorageMethodRead(d.method) {
			a = ReadOnly()
		}
		out = append(out, Tool{Name: d.method, Description: d.desc, InputSchema: schema, Annotations: a})
	}
	return out
}
