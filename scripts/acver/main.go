// Command acver asks the AutoClaw overseas sign-in endpoint for an authorize
// URL at a given claimed client version, to learn which versions the gateway
// still accepts.
//
// It answers exactly one question — "is this X-Version accepted?" — because
// that is a fact about the upstream that moves independently of everything
// else, and guessing it produced a real failure: claiming 2.0.3 answered
// code=631002 "This version is no longer supported".
//
// Usage:
//
//	go run ./scripts/acver -version 2.5.3
package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"bargainproxy/internal/cryptox"
)

const appID = "100003"

func main() {
	dsn := flag.String("dsn", "postgres://bargainproxy@127.0.0.1:55432/bargainproxy", "database dsn")
	keyFile := flag.String("key", "data/master.key", "master key file")
	cfgPath := flag.String("config", "config.json", "config.json for the app secret")
	ver := flag.String("version", "2.5.3", "X-Version to claim")
	flag.Parse()

	secret := readSecret(*cfgPath)
	if secret == "" {
		log.Fatal("no app secret")
	}
	token, uid, err := loadCreds(*dsn, *keyFile)
	if err != nil {
		log.Fatalf("creds: %v", err)
	}
	fmt.Printf("account=%s claiming X-Version=%s\n", uid, *ver)

	dev := os.Getenv("ACVER_DEVICE_ID")
	if dev == "" {
		dev = strings.Repeat("ab", 32)
	}
	m := map[string]any{"navigate_uri": "http://localhost:18432/auth/callback-zai"}
	if os.Getenv("ACVER_NOSRC") == "" {
		m["source_id"] = "autoclaw"
		m["device_id"] = dev
	}
	body, _ := json.Marshal(m)
	ts := fmt.Sprintf("%d", time.Now().Unix())
	sum := md5.Sum([]byte(appID + "&" + ts + "&" + secret))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://autoglm-api.autoglm.ai/userapi/overseasv1/zai-oauth-url", bytes.NewReader(body))
	if err != nil {
		log.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Version", *ver)
	req.Header.Set("X-Tm", "win")
	req.Header.Set("X-Product", "autoclaw")
	if ch := os.Getenv("ACVER_CHANNEL"); ch != "" {
		req.Header.Set("X-Channel", ch)
	} else {
		req.Header.Set("X-Channel", "official")
	}
	if ct := os.Getenv("ACVER_CLIENTTYPE"); ct != "" {
		req.Header.Set("X-Client-Type", ct)
	}
	if ua := os.Getenv("ACVER_UA"); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	req.Header.Set("X-Lang", "en")
	req.Header.Set("X-Auth-Appid", appID)
	req.Header.Set("X-Auth-TimeStamp", ts)
	req.Header.Set("X-Auth-Sign", hex.EncodeToString(sum[:]))
	req.Header.Set("X-Trace-Id", "0123456789abcdef")
	if o := os.Getenv("ACVER_ORIGIN"); o != "" {
		req.Header.Set("Origin", o)
		req.Header.Set("Referer", o+"/")
	}
	req.Header.Set("authorization", "Bearer "+token)

	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		log.Fatalf("transport: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	out := string(b)
	// The authorize URL is long and its content is not the answer; keep the
	// envelope visible and drop the URL.
	if i := strings.Index(out, `"oauth_url":"`); i >= 0 {
		rest := out[i+len(`"oauth_url":"`):]
		if j := strings.Index(rest, `"`); j >= 0 {
			out = out[:i] + `"oauth_url":"(URL omitted)"` + rest[j+1:]
		}
	}
	fmt.Printf("HTTP %d  %s\n", resp.StatusCode, out)
}

func readSecret(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var doc struct {
		Channels map[string]struct {
			AppSecret string `json:"app_secret"`
		} `json:"channels"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return strings.TrimSpace(doc.Channels["autoclaw"].AppSecret)
}

func loadCreds(dsn, keyFile string) (token, uid string, err error) {
	key, err := cryptox.LoadOrCreateKey(keyFile)
	if err != nil {
		return "", "", err
	}
	box, err := cryptox.New(key)
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return "", "", err
	}
	defer conn.Close(ctx)

	var enc string
	if err := conn.QueryRow(ctx,
		`select uid, creds_enc from accounts where channel='autoclaw' and realm='global' and disabled=false limit 1`).
		Scan(&uid, &enc); err != nil {
		return "", "", err
	}
	plain, err := box.Open(enc)
	if err != nil {
		return "", "", err
	}
	var c struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(plain, &c); err != nil {
		return "", "", err
	}
	return strings.TrimPrefix(c.AccessToken, "Bearer "), uid, nil
}
