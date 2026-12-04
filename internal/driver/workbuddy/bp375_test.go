package workbuddy

import (
	"testing"

	"bargainproxy/internal/uperr"
)

// BP-375: an APISIX/HTML 401 is not a credential verdict.
func TestBP375HTMLEdgePageIsNotCredentialRejection(t *testing.T) {
	if !looksLikeHTML([]byte("<!DOCTYPE html><html><body>APISIX</body></html>")) {
		t.Fatal("HTML page not detected")
	}
	if looksLikeHTML([]byte(`{"code":12153,"msg":"refresh token dead"}`)) {
		t.Fatal("JSON body misdetected as HTML")
	}
	if isCredentialRejection(uperr.EdgeBlocked(401, "edge")) {
		t.Fatal("edge block counted as a credential rejection")
	}
}
