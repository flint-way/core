package agent

import "github.com/flint-way/core/multiagent"

type WorktreeSession = multiagent.WorktreeSession

var (
	CreateWorktree = multiagent.CreateWorktree
	WorktreeDiff   = multiagent.WorktreeDiff
	RemoveWorktree = multiagent.RemoveWorktree
)
