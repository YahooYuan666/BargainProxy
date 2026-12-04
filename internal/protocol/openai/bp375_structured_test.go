package openai

import "testing"

// BP-375: response_format used to be dropped at the wire struct and logged as
// an unknown field. It now folds into IR so Qoder can honor it.
func TestBP375ChatResponseFormat(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"x"}],"response_format":{"type":"json_schema","json_schema":{"name":"user","schema":{"type":"object","properties":{"name":{"type":"string"}}},"strict":true}}}`
	req, err := ParseChatRequest([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if req.ResponseFormat == nil {
		t.Fatal("response_format dropped at ingress")
	}
	rf := req.ResponseFormat
	if rf.Type != "json_schema" || rf.Name != "user" || !rf.Strict {
		t.Fatalf("response_format = %+v", rf)
	}
	if rf.Schema["type"] != "object" {
		t.Fatalf("schema = %v", rf.Schema)
	}

	req, err = ParseChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"response_format":{"type":"json_object"}}`))
	if err != nil {
		t.Fatalf("parse json_object: %v", err)
	}
	if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_object" {
		t.Fatalf("json_object = %+v", req.ResponseFormat)
	}

	req, err = ParseChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatalf("parse absent: %v", err)
	}
	if req.ResponseFormat != nil {
		t.Fatalf("absent response_format = %+v", req.ResponseFormat)
	}
}
