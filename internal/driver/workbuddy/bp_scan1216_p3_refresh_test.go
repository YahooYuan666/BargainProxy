package workbuddy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bargainproxy/internal/uperr"
)

// BP-377 P3-4: refresh 401/403 diagnostics keep status, the WWW-Authenticate
// challenge and a body snippet so an auth failure can be triaged without
// guessing from a truncated body alone.
func TestRefreshDiagnosticsCarryStatusChallengeAndBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", error_description="session_revoked"`)
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"code":12153,"msg":"refresh token revoked"}`)
	}))
	defer upstream.Close()

	d := testDriver(upstream.URL)
	acc := accountWithRefreshToken()
	creds, err := ParseCreds(acc.Credentials())
	if err != nil {
		t.Fatalf("parse creds: %v", err)
	}
	// Expired access token: the BP-145 keep-serving path must not swallow the
	// error, so RefreshNow surfaces the diagnostic.
	creds.ExpiresAt = time.Now().Add(-time.Hour).Unix()
	raw, _ := json.Marshal(creds)
	acc.CredsJSON = raw
	err = d.RefreshNow(context.Background(), acc)
	if err == nil {
		t.Fatal("expected refresh to fail on 401")
	}
	ue, ok := uperr.As(err)
	if !ok || ue.Class != uperr.ClassAuth {
		t.Fatalf("class = %+v, want ClassAuth (err=%v)", ue, err)
	}
	msg := err.Error()
	for _, want := range []string{"status=401", "www-authenticate=", "invalid_token", "refresh token revoked"} {
		if !strings.Contains(strings.ToLower(msg), strings.ToLower(want)) {
			t.Fatalf("error %q missing %q", msg, want)
		}
	}
}
