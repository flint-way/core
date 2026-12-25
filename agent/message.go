package agent

import "github.com/flint-way/core/types"

type AttachmentKind = types.AttachmentKind

const (
	AttachmentKindImage    = types.AttachmentKindImage
	AttachmentKindDocument = types.AttachmentKindDocument
	AttachmentKindText     = types.AttachmentKindText
	AttachmentKindBinary   = types.AttachmentKindBinary
)

type Attachment = types.Attachment
type Message = types.Message
type Function = types.Function
type ToolCall = types.ToolCall
