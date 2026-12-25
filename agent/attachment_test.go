package agent

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestAttachmentPreExtractedTextAndTruncation(t *testing.T) {
	longText := strings.Repeat("a", maxTextAttachmentBytes+200)
	msg := Message{
		Role:    "user",
		Message: "请总结附件",
		Attachments: []Attachment{
			{
				ID:   "doc-1",
				Kind: AttachmentKindDocument,
				Name: "spec.pdf",
				Mime: "application/pdf",
				Text: longText,
			},
		},
	}

	got, ok := messageToOpenAIContentWithOptions(&msg, false).(string)
	if !ok {
		t.Fatalf("expected string content for text-only document attachment")
	}
	if !strings.Contains(got, "--- 附件: spec.pdf (application/pdf) ---") {
		t.Fatalf("missing attachment header in %q", got)
	}
	if len(got) >= len(longText) {
		t.Fatalf("expected text attachment to be truncated below %d, got %d", len(longText), len(got))
	}
}

func TestAttachmentImageURLAndStripImages(t *testing.T) {
	msg := Message{
		Role:    "user",
		Message: "看看这张图",
		Attachments: []Attachment{
			{
				Kind: AttachmentKindImage,
				Name: "shot.png",
				Mime: "image/png",
				URL:  "https://example.com/shot.png",
			},
		},
	}

	parts, ok := messageToOpenAIContentWithOptions(&msg, false).([]contentPart)
	if !ok || len(parts) != 2 {
		t.Fatalf("expected 2 content parts with image URL, got %T (%d)", messageToOpenAIContentWithOptions(&msg, false), len(parts))
	}
	if parts[1].ImageURL == nil || parts[1].ImageURL.URL != "https://example.com/shot.png" {
		t.Fatalf("unexpected image_url part: %+v", parts[1])
	}

	stripped, ok := messageToOpenAIContentWithOptions(&msg, true).(string)
	if !ok || !strings.Contains(stripped, "[附件: shot.png (image/png)") {
		t.Fatalf("expected stripped fallback notice, got %q", stripped)
	}
}

func TestAttachmentBackwardCompatBase64TextAndImage(t *testing.T) {
	txtB64 := base64.StdEncoding.EncodeToString([]byte("hello flintway"))
	msg := Message{
		Role:    "user",
		Message: "check both",
		Attachments: []Attachment{
			{
				Name:   "note.txt",
				Mime:   "text/plain",
				Base64: txtB64,
			},
			{
				Name:   "pixel.png",
				Mime:   "image/png",
				Base64: "data:image/png;base64,iVBORw0KGgo=",
			},
		},
	}

	parts, ok := messageToOpenAIContentWithOptions(&msg, false).([]contentPart)
	if !ok || len(parts) != 2 {
		t.Fatalf("expected 2 parts, got %T", messageToOpenAIContentWithOptions(&msg, false))
	}
	if !strings.Contains(parts[0].Text, "hello flintway") {
		t.Fatalf("expected decoded base64 text in text part, got %q", parts[0].Text)
	}
	if parts[1].ImageURL == nil || parts[1].ImageURL.URL != "data:image/png;base64,iVBORw0KGgo=" {
		t.Fatalf("unexpected base64 image part: %+v", parts[1])
	}
}
