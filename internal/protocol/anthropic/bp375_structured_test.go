package anthropic

import "testing"

// BP-375: output_config.format is Anthropic's structured-output surface
// ({type:"json_schema",schema:…}, no name/strict). It used to be dropped
// inside a known key; it now folds into IR.
func TestBP375AnthropicOutputConfigFormat(t *testing.T) {
	body := `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"x"}],"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"n":{"type":"string"}}}}}}`
	req, err := ParseMessagesRequest([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if req.ResponseFormat == nil {
		t.Fatal("output_config.format dropped at ingress")
	}
	if req.ResponseFormat.Type != "json_schema" {
		t.Fatalf("response_format = %+v", req.ResponseFormat)
	}
	if req.ResponseFormat.Schema["type"] != "object" {
		t.Fatalf("schema = %v", req.ResponseFormat.Schema)
	}

	// output_config.effort must keep working alongside format.
	body = `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"x"}],"thinking":{"type":"enabled"},"output_config":{"effort":"max","format":{"type":"json_schema","schema":{"type":"object"}}}}`
	req, err = ParseMessagesRequest([]byte(body))
	if err != nil {
		t.Fatalf("parse effort+format: %v", err)
	}
	if req.RequestedEffort != "max" {
		t.Fatalf("effort = %q", req.RequestedEffort)
	}
	if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_schema" {
		t.Fatalf("format with effort = %+v", req.ResponseFormat)
	}

	req, err = ParseMessagesRequest([]byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatalf("parse absent: %v", err)
	}
	if req.ResponseFormat != nil {
		t.Fatalf("absent format = %+v", req.ResponseFormat)
	}
}
