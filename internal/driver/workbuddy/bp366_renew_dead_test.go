package workbuddy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// BP-366 (misakano #296): a refresh session the upstream wiped is discovered
// while the access token still answers. BP-145 keeps serving; this ticket
// makes the state VISIBLE (panel: RT 失效·AT 至 <expiry>) and adds the daily
// forced probe so the discovery does not wait for the access token's death.

func TestRenewDeadMarkedOnDeadRefresh(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The 12153 refusal arrives as a non-200 (the 200 path parses the
		// success envelope — that is what "bad response" was).
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"code":12153,"message":"Session doesn't have required client"}`)
	}))
	defer upstream.Close()

	d := testDriver(upstream.URL)
	acc := accountWithRefreshToken() // AT expires in 48h: usable → BP-145
	before, _ := ParseCreds(acc.CredsJSON)
	if err := d.RefreshNow(context.Background(), acc); err != nil {
		t.Fatalf("BP-145 keeps the account in service: %v", err)
	}
	if !acc.RenewDead {
		t.Fatal("RenewDead must be set when the refresh route refuses a usable credential")
	}
	if acc.RenewDeadAt.IsZero() {
		t.Fatal("RenewDeadAt must be stamped")
	}
	if !acc.AccessExpiresAt.Equal(time.Unix(before.ExpiresAt, 0)) {
		t.Fatalf("AccessExpiresAt = %v, want the access token's own expiry %v", acc.AccessExpiresAt, time.Unix(before.ExpiresAt, 0))
	}
	// The stored credentials are untouched (BP-145 keeps the old token).
	after, _ := ParseCreds(acc.CredsJSON)
	if after.AccessToken != before.AccessToken {
		t.Fatalf("credentials changed on a refused refresh: %q → %q", before.AccessToken, after.AccessToken)
	}
}

func TestRenewDeadClearedOnSuccessfulRefresh(t *testing.T) {
	step := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step++
		if step == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"code":12153,"message":"Session doesn't have required client"}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"accessToken":"new-access","refreshToken":"new-refresh","expiresIn":5184000}}`)
	}))
	defer upstream.Close()

	d := testDriver(upstream.URL)
	acc := accountWithRefreshToken()
	if err := d.RefreshNow(context.Background(), acc); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if !acc.RenewDead {
		t.Fatal("precondition: first refresh marks RenewDead")
	}
	if err := d.RefreshNow(context.Background(), acc); err != nil {
		t.Fatalf("second refresh: %v", err)
	}
	if acc.RenewDead {
		t.Fatal("a successful refresh must clear RenewDead")
	}
	if time.Until(acc.AccessExpiresAt) < 50*24*time.Hour {
		t.Fatalf("AccessExpiresAt = %v, want the renewed token's expiry (~60d)", acc.AccessExpiresAt)
	}
}

// BP-373 rider: a refresh answering the SAME tokens must not touch the store
// (CredsDirty stays false — no pointless write, no re-read storm).
func TestSameTokenRefreshSkipsStoreWrite(t *testing.T) {
	fixed := accountWithRefreshToken()
	fixedCreds, _ := ParseCreds(fixed.CredsJSON)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Echo back the credential the account already holds.
		raw, _ := json.Marshal(map[string]any{
			"code": 0,
			"data": map[string]any{
				"accessToken":  fixedCreds.AccessToken,
				"refreshToken": fixedCreds.RefreshToken,
				"expiresIn":    int64(time.Until(time.Unix(fixedCreds.ExpiresAt, 0)).Seconds()),
			},
		})
		fmt.Fprint(w, string(raw))
	}))
	defer upstream.Close()

	d := testDriver(upstream.URL)
	acc := accountWithRefreshToken()
	acc.CredsDirty = false
	if err := d.RefreshNow(context.Background(), acc); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if acc.CredsDirty {
		t.Fatal("a same-token refresh must not mark credentials dirty (no store write)")
	}
	if acc.RenewDead {
		t.Fatal("a successful refresh must clear RenewDead")
	}
}
