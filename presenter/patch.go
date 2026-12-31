package presenter

// PatchOp 是增量补丁操作。端侧按 Op+Entity+ID 对账本地状态：
// upsert 整项替换，remove 按 ID 删除，meta 整组替换轮次标量。
type PatchOp string

const (
	PatchUpsert PatchOp = "upsert"
	PatchRemove PatchOp = "remove"
	PatchMeta   PatchOp = "meta"
)

// PatchEntity 标识补丁作用的投影实体。
type PatchEntity string

const (
	EntityTurn     PatchEntity = "turn"
	EntityApproval PatchEntity = "approval"
	EntityQueued   PatchEntity = "queued"
	EntityStep     PatchEntity = "step"
	EntityError    PatchEntity = "error"
	EntityAsk      PatchEntity = "ask"
)

// Patch 是一次归约产生的单条增量。同一批 Patch 共享 Revision
// （归约后的视图版本）；端侧发现 Revision 跳号应请求全量
// TurnView 对账，而不是猜测中间状态。
type Patch struct {
	Revision int64       `json:"revision"`
	Op       PatchOp     `json:"op"`
	Entity   PatchEntity `json:"entity"`
	ID       string      `json:"id,omitempty"`

	Meta     *TurnMeta        `json:"meta,omitempty"`
	Approval *PendingApproval `json:"approval,omitempty"`
	Queued   *QueuedItem      `json:"queued,omitempty"`
	Step     *StepNode        `json:"step,omitempty"`
	Error    *ErrorCard       `json:"error,omitempty"`
	Ask      *AskCard         `json:"ask,omitempty"`
}

// patchSet 在归约过程中收集补丁；Revision 在归约成功后统一
// 盖章。同一实体多次变更只保留最后一条（批内合并），端侧
// 收到的永远是本批的净效果。
type patchSet struct {
	patches []Patch
	index   map[string]int // entity+"\x00"+id -> 下标
	meta    bool
}

func newPatchSet() *patchSet {
	return &patchSet{index: make(map[string]int)}
}

func (ps *patchSet) add(p Patch) {
	if p.Op == PatchMeta {
		if ps.meta {
			for i := range ps.patches {
				if ps.patches[i].Op == PatchMeta {
					ps.patches[i] = p
					return
				}
			}
		}
		ps.meta = true
		ps.patches = append(ps.patches, p)
		return
	}
	key := string(p.Entity) + "\x00" + p.ID
	if i, ok := ps.index[key]; ok {
		ps.patches[i] = p
		return
	}
	ps.index[key] = len(ps.patches)
	ps.patches = append(ps.patches, p)
}

func (ps *patchSet) upsertApproval(a PendingApproval) {
	cp := a
	ps.add(Patch{Op: PatchUpsert, Entity: EntityApproval, ID: a.ID, Approval: &cp})
}

func (ps *patchSet) upsertQueued(q QueuedItem) {
	cp := q
	cp.AttachmentRefs = append([]Ref(nil), q.AttachmentRefs...)
	ps.add(Patch{Op: PatchUpsert, Entity: EntityQueued, ID: q.ID, Queued: &cp})
}

func (ps *patchSet) upsertStep(s StepNode) {
	cp := s
	ps.add(Patch{Op: PatchUpsert, Entity: EntityStep, ID: s.ID, Step: &cp})
}

func (ps *patchSet) removeStep(id string) {
	ps.add(Patch{Op: PatchRemove, Entity: EntityStep, ID: id})
}

func (ps *patchSet) upsertError(e ErrorCard) {
	cp := e
	ps.add(Patch{Op: PatchUpsert, Entity: EntityError, ID: e.ID, Error: &cp})
}

func (ps *patchSet) upsertAsk(a AskCard) {
	cp := a
	cp.Questions = append([]AskQuestion(nil), a.Questions...)
	if a.Answers != nil {
		cp.Answers = make(map[string]string, len(a.Answers))
		for k, v := range a.Answers {
			cp.Answers[k] = v
		}
	}
	ps.add(Patch{Op: PatchUpsert, Entity: EntityAsk, ID: a.ID, Ask: &cp})
}

func (ps *patchSet) markMeta() {
	ps.add(Patch{Op: PatchMeta, Entity: EntityTurn})
}

// finalize 用最终视图填充 meta 载荷并盖 Revision 章。
func (ps *patchSet) finalize(v TurnView) []Patch {
	if len(ps.patches) == 0 {
		return nil
	}
	for i := range ps.patches {
		ps.patches[i].Revision = v.Revision
		if ps.patches[i].Op == PatchMeta {
			m := v.meta()
			ps.patches[i].Meta = &m
		}
	}
	return ps.patches
}
