package agent

import (
	"strings"

	"github.com/charmbracelet/log"
	"github.com/flint-way/core/memory"
)

const (
	experienceMarker           = memory.ExperienceMarker
	defaultExperiencePromptCap = 2000
)

type Experience = memory.Experience
type ExperienceStore = memory.ExperienceStore
type RememberLessonTool = memory.RememberLessonTool
type RecallLessonsTool = memory.RecallLessonsTool
type AutoLesson = memory.AutoLesson
type autoLessonCounter = memory.AutoLessonCounter

var NewExperienceStore = memory.NewExperienceStore

func firstLineOr(s string, max int) string {
	return memory.FirstLineOr(s, max)
}

// EnableExperiences 初始化跨会话经验记忆并注册 remember_lesson / recall_lessons 工具，返回已加载经验条数。
func (a *Agent) EnableExperiences(globalPath, workspaceDir string) int {
	if workspaceDir == "" {
		workspaceDir = a.WorkDir
	}
	store := NewExperienceStore(globalPath, workspaceDir)
	a.ExperienceStore = store
	a.EnableExperience = true

	if a.registry != nil {
		if _, err := a.registry.GetTool("remember_lesson"); err != nil {
			_ = a.Register(&RememberLessonTool{Store: store})
		}
		if _, err := a.registry.GetTool("recall_lessons"); err != nil {
			_ = a.Register(&RecallLessonsTool{Store: store})
		}
	}
	return len(store.List(""))
}

// autoRememberLesson 由运行时事件调用：按 Key 计数，达到 MinCount 才写入 ExperienceStore。
func (a *Agent) autoRememberLesson(l AutoLesson) {
	if a == nil || !a.EnableExperience || a.ExperienceStore == nil {
		return
	}
	lesson := strings.TrimSpace(l.Lesson)
	if lesson == "" {
		return
	}
	minCount := l.MinCount
	if minCount <= 0 {
		minCount = 1
	}
	if a.lessonCounts == nil {
		a.lessonCounts = &autoLessonCounter{}
	}
	if a.lessonCounts.Bump(l.Key) < minCount {
		return
	}
	cat := l.Category
	if cat == "" {
		cat = "pitfall"
	}
	tags := append([]string{"auto"}, l.Tags...)
	if _, err := a.ExperienceStore.Remember(Experience{
		Category: cat,
		Lesson:   lesson,
		Tags:     tags,
	}); err != nil {
		log.Debug("自动经验沉淀失败", "key", l.Key, "err", err)
	} else {
		a.emitEvent(EventLesson, map[string]interface{}{
			"phase": "auto_remembered", "key": l.Key, "category": cat, "lesson": lesson,
		})
	}
}

// InjectExperiences 检索与当前输入相关的历史经验并注入上下文。
func (a *Agent) InjectExperiences(query string) {
	if a == nil || !a.EnableExperience || a.ExperienceStore == nil {
		return
	}
	block := a.ExperienceStore.FormatPromptBlock(query, 5, defaultExperiencePromptCap)
	if block == "" {
		a.Messages = upsertTailSystemMessage(a.Messages, experienceMarker, nil)
		return
	}
	expMsg := Message{
		Role:    "system",
		Message: block,
	}
	a.Messages = upsertTailSystemMessage(a.Messages, experienceMarker, &expMsg)
}
