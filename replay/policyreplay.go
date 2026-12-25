package replay

import (
	"bufio"
	"encoding/json"
	"fmt"
	"github.com/flint-way/core/agent/policy"
	"os"
	"sort"
	"strings"
	"time"
)

// PolicyReplayChange 描述一次历史审计记录在当前策略下的判定变化类型。
type PolicyReplayChange string

const (
	// PolicyReplayTightened 过去放行（或只需普通审批）的操作，在当前策略下被收紧到更高风险等级。
	PolicyReplayTightened PolicyReplayChange = "tightened"
	// PolicyReplayRelaxed 过去被拦到更高级别的操作，在当前策略下降级了。
	PolicyReplayRelaxed PolicyReplayChange = "relaxed"
	// PolicyReplayUnchanged 当前判定与历史判定一致。
	PolicyReplayUnchanged PolicyReplayChange = "unchanged"
)

// PolicyReplayDiff 单条历史工具调用在当前策略下的重判结果。
type PolicyReplayDiff struct {
	Timestamp          time.Time          `json:"timestamp"`
	SessionID          string             `json:"session_id,omitempty"`
	Tool               string             `json:"tool"`
	HistoricalTier     string             `json:"historical_tier"`
	CurrentTier        string             `json:"current_tier"`
	Change             PolicyReplayChange `json:"change"`
	Reason             string             `json:"reason,omitempty"`
	HistoricalDecision string             `json:"historical_decision,omitempty"`
}

// PolicyReplayReport 一次策略回放的汇总报告。
type PolicyReplayReport struct {
	GeneratedAt time.Time          `json:"generated_at"`
	Total       int                `json:"total"`
	Tightened   int                `json:"tightened"`
	Relaxed     int                `json:"relaxed"`
	Unchanged   int                `json:"unchanged"`
	Skipped     int                `json:"skipped"`
	Diffs       []PolicyReplayDiff `json:"diffs"`
}

// FormatPolicyReplayReport 把策略回放报告渲染成人类可读的多行文本。
func FormatPolicyReplayReport(rep *PolicyReplayReport) string {
	if rep == nil || rep.Total == 0 {
		return "暂无可回放的审计记录。"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "=== 策略回归回放（共 %d 条）===\n", rep.Total)
	fmt.Fprintf(&b, "收紧 %d · 放宽 %d · 不变 %d · 跳过 %d\n", rep.Tightened, rep.Relaxed, rep.Unchanged, rep.Skipped)
	if rep.Tightened == 0 && rep.Relaxed == 0 {
		b.WriteString("所有历史调用在当前策略下的判定与当时一致。\n")
		return b.String()
	}
	b.WriteString("--- 发生变化的调用 ---\n")
	for _, d := range rep.Diffs {
		if d.Change == PolicyReplayUnchanged {
			continue
		}
		fmt.Fprintf(&b, "[%s] %s  %s → %s  (%s)  %s\n",
			d.Timestamp.Format("15:04:05"), d.Tool, d.HistoricalTier, d.CurrentTier, d.Change, d.Reason)
	}
	return b.String()
}

// tierDelta 比较历史等级与当前等级：now 更高 = 收紧，now 更低 = 放宽。
func TierDelta(hist, now string) PolicyReplayChange {
	d := TierRank(now) - TierRank(hist)
	switch {
	case d > 0:
		return PolicyReplayTightened
	case d < 0:
		return PolicyReplayRelaxed
	default:
		return PolicyReplayUnchanged
	}
}

func TierRank(t string) int {
	switch t {
	case policy.RiskL0Safe:
		return 0
	case policy.RiskL1Elevated:
		return 1
	case policy.RiskL2Critical:
		return 2
	case policy.RiskL3Forbidden:
		return 3
	}
	return -1
}

// readAuditFile 读取单个 audit jsonl 文件；文件不存在返回空切片，不视为错误。
func readAuditFile(p string) ([]policy.AuditEntry, error) {
	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var out []policy.AuditEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 16*1024), 512*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var e policy.AuditEntry
		if err := json.Unmarshal([]byte(line), &e); err == nil {
			out = append(out, e)
		}
	}
	return out, scanner.Err()
}

// sortDiffsByTime 保证输出按时间从旧到新（读入时已基本有序，这里兜底）。
func sortDiffsByTime(diffs []PolicyReplayDiff) {
	sort.SliceStable(diffs, func(i, j int) bool {
		return diffs[i].Timestamp.Before(diffs[j].Timestamp)
	})
}

// ReplayAuditPolicy 对指定审计文件执行策略回归重放。
func ReplayAuditPolicy(auditPath, workDir string, customRisky map[string]bool) (*PolicyReplayReport, error) {
	var entries []policy.AuditEntry
	for _, path := range []string{auditPath + ".1", auditPath} {
		got, err := readAuditFile(path)
		if err != nil {
			return nil, err
		}
		entries = append(entries, got...)
	}

	rep := &PolicyReplayReport{GeneratedAt: time.Now()}
	for _, e := range entries {
		switch e.Decision {
		case "allowed", "denied", "forbidden":
		default:
			rep.Skipped++
			continue
		}
		dec := policy.Evaluate(workDir, e.Tool, e.Arguments, customRisky)
		chg := TierDelta(e.Tier, dec.Tier)
		switch chg {
		case PolicyReplayTightened:
			rep.Tightened++
		case PolicyReplayRelaxed:
			rep.Relaxed++
		default:
			rep.Unchanged++
		}
		rep.Total++
		rep.Diffs = append(rep.Diffs, PolicyReplayDiff{
			Timestamp:          e.Timestamp,
			SessionID:          e.SessionID,
			Tool:               e.Tool,
			HistoricalTier:     e.Tier,
			CurrentTier:        dec.Tier,
			Change:             chg,
			Reason:             dec.Reason,
			HistoricalDecision: e.Decision,
		})
	}
	sortDiffsByTime(rep.Diffs)
	return rep, nil
}
