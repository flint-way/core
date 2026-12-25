package replay

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/flint-way/core/agent/observability"
	"github.com/flint-way/core/agent/policy"
	"github.com/flint-way/core/types"
)

// ReplayOptions 描述一次反事实回放的变量。
type ReplayOptions struct {
	Model        string
	SystemPrompt string
	ToolSet      []string
	MaxSteps     int
	Worktree     bool
	KeepWorktree bool
}

// ReplayResult 一次轨迹回放的完整结构化产出。
type ReplayResult struct {
	ReplayID       string    `json:"replay_id"`
	OriginRun      string    `json:"origin_run"`
	Task           string    `json:"task"`
	Model          string    `json:"model"`
	SystemPrompt   string    `json:"system_prompt,omitempty"`
	ToolSet        []string  `json:"tool_set,omitempty"`
	Steps          int       `json:"steps"`
	ToolSeq        []string  `json:"tool_seq"`
	FilesTouched   []string  `json:"files_touched"`
	CostUSD        float64   `json:"cost_usd"`
	Tokens         int64     `json:"tokens"`
	DurationMs     int64     `json:"duration_ms"`
	StopReason     string    `json:"stop_reason"`
	Answer         string    `json:"answer,omitempty"`
	WorktreePath   string    `json:"worktree_path,omitempty"`
	WorktreeBranch string    `json:"worktree_branch,omitempty"`
	WorktreeDiff   string    `json:"worktree_diff,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	Error          string    `json:"error,omitempty"`
}

// ReplayDiff 对比两条回放轨迹（或"回放 vs 原始 run"）。
type ReplayDiff struct {
	A                string   `json:"a"`
	B                string   `json:"b"`
	ToolSeqOnlyA     []string `json:"tool_seq_only_a,omitempty"`
	ToolSeqOnlyB     []string `json:"tool_seq_only_b,omitempty"`
	DivergeStep      int      `json:"diverge_step"`
	SameFiles        bool     `json:"same_files"`
	FilesOnlyA       []string `json:"files_only_a,omitempty"`
	FilesOnlyB       []string `json:"files_only_b,omitempty"`
	CostDelta        float64  `json:"cost_delta"`
	TokensDelta      int64    `json:"tokens_delta"`
	StepsDelta       int      `json:"steps_delta"`
	SameStopReason   bool     `json:"same_stop_reason"`
	AnswerSimilarity float64  `json:"answer_similarity"`
}

// ToolSeqFromMessages 统计工具调用序列（含重复），供 diff 用。
func ToolSeqFromMessages(msgs []types.Message) []string {
	var seq []string
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if n := strings.TrimSpace(tc.Function.Name); n != "" {
				seq = append(seq, n)
			}
		}
	}
	return seq
}

// FilesTouchedFromMessages 从写/改/删工具的 tool_call 参数里提取路径。
func FilesTouchedFromMessages(msgs []types.Message) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if !policy.IsFSWriteTool(tc.Function.Name) {
				continue
			}
			args := policy.ParseArgsMap(tc.Function.Arguments)
			for _, k := range []string{"path", "file", "source", "src", "from"} {
				if p := strings.TrimSpace(policy.StrArg(args, k)); p != "" && !seen[p] {
					seen[p] = true
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// FilesTouchedFromTrace 从轨迹事件中提取被写工具触及的文件路径。
func FilesTouchedFromTrace(events []observability.TraceEvent) []string {
	seen := map[string]bool{}
	var out []string
	for _, ev := range events {
		if !policy.IsFSWriteTool(ev.Tool) {
			continue
		}
		if ev.Type != "tool_validated" && ev.Type != "tool_completed" {
			continue
		}
		args := policy.ParseArgsMap(ev.Detail)
		for _, k := range []string{"path", "file", "source", "src", "from"} {
			if p := strings.TrimSpace(policy.StrArg(args, k)); p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// ExtractTaskFromTrace 从轨迹事件中提取用户原始任务文本。
func ExtractTaskFromTrace(events []observability.TraceEvent) string {
	for _, ev := range events {
		if ev.Type == "user_prompt" && strings.TrimSpace(ev.Detail) != "" {
			return ev.Detail
		}
	}
	return ""
}

// RecordReplay把回放结果落盘到 storeDir/<replay_id>.json。
func RecordReplay(storeDir string, res ReplayResult) {
	if res.ReplayID == "" || !observability.IsSafeTraceID(res.ReplayID) {
		return
	}
	if os.MkdirAll(storeDir, 0o755) != nil {
		return
	}
	data, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(storeDir, res.ReplayID+".json"), data, 0o644)
}

// ListReplays 返回已持久化的回放 id（按修改时间倒序，最多 limit 条）。
func ListReplays(storeDir string, limit int) []string {
	if limit <= 0 {
		limit = 20
	}
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		return nil
	}
	type item struct {
		id string
		t  time.Time
	}
	var items []item
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, item{id: strings.TrimSuffix(e.Name(), ".json"), t: info.ModTime()})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].t.After(items[j].t) })
	if len(items) > limit {
		items = items[:limit]
	}
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.id
	}
	return out
}

// GetReplay 读取一个已持久化的回放结果。
func GetReplay(storeDir, id string) (ReplayResult, bool) {
	if !observability.IsSafeTraceID(id) {
		return ReplayResult{}, false
	}
	data, err := os.ReadFile(filepath.Join(storeDir, id+".json"))
	if err != nil {
		return ReplayResult{}, false
	}
	var res ReplayResult
	if err := json.Unmarshal(data, &res); err != nil {
		return ReplayResult{}, false
	}
	return res, true
}

// DiffReplays 对比两条轨迹（也可以是"原始 run 投影 vs 回放"）。
func DiffReplays(x, y ReplayResult) ReplayDiff {
	d := ReplayDiff{A: x.ReplayID, B: y.ReplayID, DivergeStep: -1}
	setX, setY := stringSet(x.ToolSeq), stringSet(y.ToolSeq)
	for _, s := range x.ToolSeq {
		if !setY[s] {
			d.ToolSeqOnlyA = appendOnce(d.ToolSeqOnlyA, s)
		}
	}
	for _, s := range y.ToolSeq {
		if !setX[s] {
			d.ToolSeqOnlyB = appendOnce(d.ToolSeqOnlyB, s)
		}
	}
	n := len(x.ToolSeq)
	if len(y.ToolSeq) < n {
		n = len(y.ToolSeq)
	}
	for i := 0; i < n; i++ {
		if x.ToolSeq[i] != y.ToolSeq[i] {
			d.DivergeStep = i + 1
			break
		}
	}
	if d.DivergeStep < 0 && len(x.ToolSeq) != len(y.ToolSeq) {
		d.DivergeStep = n + 1
	}
	fx, fy := stringSet(x.FilesTouched), stringSet(y.FilesTouched)
	for f := range fx {
		if !fy[f] {
			d.FilesOnlyA = append(d.FilesOnlyA, f)
		}
	}
	for f := range fy {
		if !fx[f] {
			d.FilesOnlyB = append(d.FilesOnlyB, f)
		}
	}
	sort.Strings(d.FilesOnlyA)
	sort.Strings(d.FilesOnlyB)
	d.SameFiles = len(d.FilesOnlyA) == 0 && len(d.FilesOnlyB) == 0
	d.CostDelta = y.CostUSD - x.CostUSD
	d.TokensDelta = y.Tokens - x.Tokens
	d.StepsDelta = y.Steps - x.Steps
	d.SameStopReason = x.StopReason == y.StopReason
	d.AnswerSimilarity = NgramJaccard(x.Answer, y.Answer, 5)
	return d
}

func stringSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, s := range items {
		m[s] = true
	}
	return m
}

func appendOnce(dst []string, s string) []string {
	for _, d := range dst {
		if d == s {
			return dst
		}
	}
	return append(dst, s)
}

// NgramJaccard 字符级 n-gram Jaccard 相似度（n=5）。
func NgramJaccard(x, y string, n int) float64 {
	if n <= 0 {
		n = 5
	}
	rx, ry := []rune(x), []rune(y)
	if len(rx) == 0 && len(ry) == 0 {
		return 1
	}
	if len(rx) < n || len(ry) < n {
		return 0
	}
	gx := map[string]bool{}
	for i := 0; i+n <= len(rx); i++ {
		gx[string(rx[i:i+n])] = true
	}
	gy := map[string]bool{}
	for i := 0; i+n <= len(ry); i++ {
		gy[string(ry[i:i+n])] = true
	}
	inter := 0
	for g := range gx {
		if gy[g] {
			inter++
		}
	}
	union := len(gx) + len(gy) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}
