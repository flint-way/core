package agent

import "github.com/goagent/core/multiagent"

type WorktreeSession = multiagent.WorktreeSession

var (
	CreateWorktree = multiagent.CreateWorktree
	WorktreeDiff   = multiagent.WorktreeDiff
	RemoveWorktree = multiagent.RemoveWorktree
)
