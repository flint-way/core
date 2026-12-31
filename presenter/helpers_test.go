package presenter

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)

func at(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }

func mustApply(t *testing.T, r *Reducer, v TurnView, ev Event) (TurnView, []Patch) {
	t.Helper()
	next, patches, err := r.Apply(v, ev)
	if err != nil {
		t.Fatalf("Apply(%s) 失败: %v", ev.Kind, err)
	}
	return next, patches
}

func approvalEvent(id string, sec int) Event {
	return Event{
		Kind: EventApprovalRequested, At: at(sec),
		Approval: &PendingApproval{
			ID: id, Kind: ApprovalTool, ToolName: "write_file",
			Title: "写入文件", Summary: "写入 /tmp/a.txt",
			ArgsRef:      Ref{Kind: RefToolArgs, ID: "args-" + id, Preview: `{"path":"/tmp/a.txt"}`},
			RiskTier:     RiskL1Elevated,
			Rememberable: true,
			ExpiresAt:    at(sec + 60),
		},
	}
}

func resolvedEvent(id string, status ApprovalStatus, sec int) Event {
	return Event{
		Kind: EventApprovalResolved, At: at(sec),
		ApprovalID: id, ApprovalStatus: status,
	}
}
