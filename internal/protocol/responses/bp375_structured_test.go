package responses

import "testing"

// BP-375: text.format is the Responses structured-output surface. It used to
// be logged as an ignored field; it now folds into IR.
func TestBP375ResponsesTextFormat(t *testing.T) {
	body := `{"model":"m","input":"x","text":{"format":{"type":"json_schema","name":"u","schema":{"type":"object","properties":{"n":{"type":"string"}}}}}}`
	req, err := ParseRequest([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if req.ResponseFormat == nil {
		t.Fatal("text.format dropped at ingress")
	}
	if req.ResponseFormat.Type != "json_schema" || req.ResponseFormat.Name != "u" {
		t.Fatalf("response_format = %+v", req.ResponseFormat)
	}
	if req.ResponseFormat.Schema["type"] != "object" {
		t.Fatalf("schema = %v", req.ResponseFormat.Schema)
	}

	req, err = ParseRequest([]byte(`{"model":"m","input":"x","text":{"format":{"type":"json_object"}}}`))
	if err != nil {
		t.Fatalf("parse json_object: %v", err)
	}
	if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_object" {
		t.Fatalf("json_object = %+v", req.ResponseFormat)
	}

	req, err = ParseRequest([]byte(`{"model":"m","input":"x"}`))
	if err != nil {
		t.Fatalf("parse absent: %v", err)
	}
	if req.ResponseFormat != nil {
		t.Fatalf("absent text.format = %+v", req.ResponseFormat)
	}
}
