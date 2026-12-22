package relay

import (
	"errors"
	"regexp"
	"strings"
)

func withGeneratedPlan(docs []ActionDoc, t AgentTask) []ActionDoc {
	out := make([]ActionDoc, 0, len(docs)+1)
	for _, d := range docs {
		if d.Path == generatedActionPlanPath {
			d.Path = legacyActionPlanPath
		}
		if d.Path != generatedActionPlanPath {
			out = append(out, d)
		}
	}
	return append(out, generatedPlanDoc(t.Owner, t.ID))
}

// generatedPlanDoc 是按名册当下生成的「计划.md」那一条目录项（库里没有它的行）。
func generatedPlanDoc(owner, taskID string) ActionDoc {
	return ActionDoc{Owner: owner, TaskID: taskID, Path: generatedActionPlanPath, Kind: docKindOther, Version: 1, WriterKind: "generated"}
}

// withLegacyPlanName 只做 withGeneratedPlan 的改名那一半：库里手写的旧「计划.md」让位给按名册生成的那份，显示为「旧版计划.md」。
func withLegacyPlanName(docs []ActionDoc) []ActionDoc {
	out := make([]ActionDoc, 0, len(docs))
	for _, d := range docs {
		if d.Path == generatedActionPlanPath {
			d.Path = legacyActionPlanPath
		}
		out = append(out, d)
	}
	return out
}

const generatedActionPlanPath = "计划.md"
const legacyActionPlanPath = "旧版计划.md"

var localActionPath = regexp.MustCompile(`(?:^|[\s(\x60"':])((?:/home/|/Users/|~/|[A-Za-z]:[\\/])[^\s\x60]+)`)
var qualifiedActionPath = regexp.MustCompile(`@[^\s:@]+:$`)
var localFactDirective = regexp.MustCompile(`先读(?:取)?|任务依据|事实来源|(?i)\bread\s+(this\s+)?first\b|\bsource of truth\b|\btask basis\b`)

func actionDocContract(path, kind string, content []byte) ([]string, error) {
	if path == generatedActionPlanPath || path == legacyActionPlanPath {
		return nil, errors.New("generated_doc_readonly")
	}
	protected := kind == docKindGoal || kind == docKindBrief || path == "目标.md" || strings.HasPrefix(path, "任务单/") || strings.HasPrefix(path, "标准/")
	for _, loc := range localActionPath.FindAllSubmatchIndex(content, -1) {
		before := string(content[:loc[2]])
		lineStart := strings.LastIndexByte(before, '\n') + 1
		prefix := before[lineStart:]
		if qualifiedActionPath.MatchString(prefix) && !localFactDirective.MatchString(prefix) {
			continue
		}
		if protected {
			return nil, errors.New("local_path_reference")
		}
		return []string{"local_path_reference"}, nil
	}
	return nil, nil
}

func hasUnqualifiedDocPaths(content []byte) bool {
	for _, loc := range localActionPath.FindAllSubmatchIndex(content, -1) {
		if !qualifiedActionPath.Match(content[:loc[2]]) {
			return true
		}
	}
	return false
}
