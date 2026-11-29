package autoclaw

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bargainproxy/internal/config"
	"bargainproxy/internal/model"
)

// BP-370 (plugins/autoclaw 0.2.30 19ceebf751): AutoClaw 2.6's streak card is a
// SECOND check-in (+300/day), independent of the task-list daily_signin. The
// official client claims both; an already-claimed card is done, and 650301
// notEligible is not a failure.
func cardDriver(base string) *Driver {
	return New(config.AutoClawSettings{Enabled: true, UserAPIBase: base, AppSecret: "sec"}, nil)
}

func cardAccount() *model.Account {
	raw, _ := json.Marshal(map[string]any{"access_token": "tok-1", "uid": "a-1"})
	return &model.Account{ID: "autoclaw:a-1", Channel: model.ChannelAutoClaw, CredsJSON: raw}
}

// cardServer serves the card GET and the claim POST with the given card state
// and claim code; claimCalls counts the POSTs actually made.
func cardServer(t *testing.T, claimStatus string, visible bool, claimCode int, claimBody string) (*httptest.Server, *int) {
	claimCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/checkin/card"):
			fmt.Fprintf(w, `{"code":0,"data":{"biz_date":"2026-11-29","card_visible":%t,"claim_status":%q,"claimable_amount":300,"daily_amount":300}}`, visible, claimStatus)
		case strings.HasSuffix(r.URL.Path, "/checkin/claim"):
			claimCalls++
			if claimCode == 0 && claimBody != "" {
				fmt.Fprintf(w, `{"code":0,"msg":"ok","data":%s}`, claimBody)
				return
			}
			fmt.Fprintf(w, `{"code":%d,"msg":"refused"}`, claimCode)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &claimCalls
}

func TestClaimCardUnclaimedGrants(t *testing.T) {
	srv, calls := cardServer(t, "unclaimed", true, 0, `{"amount":300}`)
	d := cardDriver(srv.URL)
	claimed, reward, note, err := d.ClaimCheckinCard(context.Background(), cardAccount())
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if !claimed || reward != 300 {
		t.Fatalf("claimed=%v reward=%d, want true/300", claimed, reward)
	}
	if !strings.Contains(note, "300") {
		t.Fatalf("note = %q, want the amount named", note)
	}
	if *calls != 1 {
		t.Fatalf("claim POSTs = %d, want 1", *calls)
	}
}

// An already-claimed card is DONE: the claim endpoint is never called (that
// would spend nothing but is still a pointless round trip on a spent day).
func TestClaimCardAlreadyClaimedSkipsPost(t *testing.T) {
	srv, calls := cardServer(t, "claimed", true, 0, "")
	d := cardDriver(srv.URL)
	claimed, _, note, err := d.ClaimCheckinCard(context.Background(), cardAccount())
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claimed {
		t.Fatal("an already-claimed card must not report a new claim")
	}
	if *calls != 0 {
		t.Fatalf("claim POSTs = %d, want 0 (card already claimed)", *calls)
	}
	if !strings.Contains(note, "已领") {
		t.Fatalf("note = %q, want the already-claimed wording", note)
	}
}

// 650301 notEligible and 650304 alreadyClaimed are not failures; a real
// business refusal still surfaces as an error.
func TestClaimCardCodes(t *testing.T) {
	for _, tc := range []struct {
		code     int
		wantErr  bool
		wantNote string
	}{
		{650301, false, "条件"},
		{650304, false, "已领"},
		{650302, false, "处理中"},
		{410000, true, ""},
	} {
		srv, _ := cardServer(t, "unclaimed", true, tc.code, "")
		d := cardDriver(srv.URL)
		claimed, _, note, err := d.ClaimCheckinCard(context.Background(), cardAccount())
		if tc.wantErr {
			if err == nil {
				t.Fatalf("code %d must surface as an error", tc.code)
			}
			continue
		}
		if err != nil {
			t.Fatalf("code %d must not be an error: %v", tc.code, err)
		}
		if claimed {
			t.Fatalf("code %d must not report a claim", tc.code)
		}
		if !strings.Contains(note, tc.wantNote) {
			t.Fatalf("code %d note = %q, want it to contain %q", tc.code, note, tc.wantNote)
		}
	}
}

// A card the experiment did not open for this account is nothing to claim.
func TestClaimCardNotVisible(t *testing.T) {
	srv, calls := cardServer(t, "unclaimed", false, 0, "")
	d := cardDriver(srv.URL)
	claimed, _, note, err := d.ClaimCheckinCard(context.Background(), cardAccount())
	if err != nil {
		t.Fatalf("invisible card must not error: %v", err)
	}
	if claimed || *calls != 0 {
		t.Fatalf("invisible card: claimed=%v posts=%d, want false/0", claimed, *calls)
	}
	if !strings.Contains(note, "未对") && !strings.Contains(note, "实验组") {
		t.Fatalf("note = %q, want the experiment-group wording", note)
	}
}

// BP-370: the card route is LANE-SCOPED. An overseas account must go to the
// autoglm.ai host with the 2.6.1 build; sending it to the CN acceleration
// domain answers 401 「用户未登录」, which is a lane mismatch, not a dead
// credential — the field case that made the card unreadable for a global
// account while task-list check-in worked fine.
func TestCheckinHostsLaneScoped(t *testing.T) {
	d := cardDriver("https://cn.example")

	cn := &model.Account{ID: "autoclaw:cn-1", Channel: model.ChannelAutoClaw,
		CredsJSON: mustJSON(map[string]any{"access_token": "t", "uid": "cn-1", "region": "cn"})}
	cnHosts := d.checkinHosts(cn)
	if len(cnHosts) != 2 {
		t.Fatalf("CN hosts = %v, want the acceleration host plus its fallback", cnHosts)
	}
	if cnHosts[0] != "https://cn.example" || cnHosts[1] != cnCheckinFallbackHost {
		t.Fatalf("CN hosts = %v, want [https://cn.example %s]", cnHosts, cnCheckinFallbackHost)
	}
	if v := d.cardVersionFor(mustCreds(cn)); v != cnCardVersion {
		t.Fatalf("CN version = %q, want %q", v, cnCardVersion)
	}

	global := &model.Account{ID: "autoclaw:g-1", Channel: model.ChannelAutoClaw,
		CredsJSON: mustJSON(map[string]any{"access_token": "t", "uid": "g-1", "region": "global"})}
	gHosts := d.checkinHosts(global)
	if len(gHosts) != 1 {
		t.Fatalf("global hosts = %v, want exactly one (autoglm.ai, no CN fallback)", gHosts)
	}
	if strings.Contains(gHosts[0], "zhipuai.cn") {
		t.Fatalf("global host = %q, must never be the CN domain", gHosts[0])
	}
	if v := d.cardVersionFor(mustCreds(global)); v != globalCardVersion {
		t.Fatalf("global version = %q, want %q (the overseas 2.6.1 build)", v, globalCardVersion)
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func mustCreds(acc *model.Account) *Creds {
	c, _ := ParseCreds(acc.CredsJSON)
	return c
}
