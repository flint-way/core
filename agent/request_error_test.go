package agent

import (
	"strings"
	"testing"
)

func TestExtractAPIErrorDetailPreservesProviderRaw(t *testing.T) {
	body := `{"error":{"message":"Provider returned error","code":400,"metadata":{"provider_name":"Beam","raw":"{\"error\":{\"message\":\"context length exceeded\"}}"}}}` 
	got := extractAPIErrorDetail(body)
	if !strings.Contains(got, "context length") {
		t.Fatalf("detail lost: %q", got)
	}
}
func TestMediaUnsupportedKilo404(t *testing.T) {
	err := &apiError{StatusCode: 404, Msg: "No endpoints found that support image input"}
	if !isMediaUnsupportedError(err) {
		t.Fatal("kilo image 404 not classified")
	}
}
func TestContextLengthAndFriendly(t *testing.T) {
	err := &apiError{StatusCode: 400, Msg: "maximum context length exceeded"}
	if !isContextLengthError(err) {
		t.Fatal("context not classified")
	}
	if got := formatFriendlyAPIError(400, `{"error":{"message":"maximum context length exceeded"}}`); !strings.Contains(got, "上下文超过") {
		t.Fatalf("friendly=%q", got)
	}
}
