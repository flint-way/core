// Package events is a compatibility alias for
// github.com/flint-way/core/events, which was promoted out of the agent
// package so lower layers no longer import agent subpackages.
//
// Deprecated: import github.com/flint-way/core/events instead.
package events

import coreevents "github.com/flint-way/core/events"

type (
	EventType      = coreevents.EventType
	RetryEventData = coreevents.RetryEventData
	Event          = coreevents.Event
	EventBus       = coreevents.EventBus
)

const (
	EventReasoning     = coreevents.EventReasoning
	EventTool          = coreevents.EventTool
	EventSteps         = coreevents.EventSteps
	EventRunState      = coreevents.EventRunState
	EventQueue         = coreevents.EventQueue
	EventInputInjected = coreevents.EventInputInjected
	EventFailover      = coreevents.EventFailover
	EventRetry         = coreevents.EventRetry
	EventTrace         = coreevents.EventTrace
	EventTask          = coreevents.EventTask
	EventPlan          = coreevents.EventPlan
	EventAskUser       = coreevents.EventAskUser
	EventSubAgent      = coreevents.EventSubAgent
	EventDryRun        = coreevents.EventDryRun
	EventCost          = coreevents.EventCost
	EventLesson        = coreevents.EventLesson
	EventTodo          = coreevents.EventTodo
	EventSchedule      = coreevents.EventSchedule
	EventPreempt       = coreevents.EventPreempt
	EventQueueDeferred = coreevents.EventQueueDeferred
	EventPresenter     = coreevents.EventPresenter
)

var NewEventBus = coreevents.NewEventBus
