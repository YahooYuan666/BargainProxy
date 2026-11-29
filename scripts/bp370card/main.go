//go:build ignore

// BP-370 只读诊断：对真实账号执行「读卡」GET（不 claim、不改任何状态），
// 打印上游原始状态码与响应体。用来定位 401「用户未登录」到底是 header、
// host 还是 token 的问题。
//
// 用法：
//
//	go run scripts/bp370card/main.go -uid 182537
//	go run scripts/bp370card/main.go -uid 182537 -variant tasklist
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"bargainproxy/internal/config"
	"bargainproxy/internal/cryptox"
	"bargainproxy/internal/driver/autoclaw"
	"bargainproxy/internal/model"
)

func main() {
	uid := flag.String("uid", "", "autoclaw account uid in the local DB")
	credsPath := flag.String("creds", "", "or a credential JSON file")
	variant := flag.String("variant", "card", "card | tasklist (which header family's token to reuse)")
	flag.Parse()

	var raw []byte
	var err error
	if *credsPath != "" {
		raw, err = os.ReadFile(*credsPath)
	} else if *uid != "" {
		raw, err = loadCredsFromDB(*uid)
	} else {
		log.Fatal("need -uid or -creds")
	}
	if err != nil {
		log.Fatalf("creds: %v", err)
	}
	c, err := autoclaw.ParseCreds(raw)
	if err != nil {
		log.Fatalf("parse creds: %v", err)
	}
	fmt.Printf("uid=%s region=%q tokenLen=%d deviceID=%q\n", c.UID, c.Region, len(c.AccessToken), c.DeviceID)

	cfg, err := config.Load("config.json")
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	acc := &model.Account{ID: "autoclaw:" + c.UID, Channel: model.ChannelAutoClaw, CredsJSON: raw}
	d := autoclaw.New(cfg.Channels.AutoClaw, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	switch *variant {
	case "tasklist":
		// Does the task-list path (which pays +400) still work with this token
		// right now? If it does, the token is fine and the card route's
		// headers/host are the difference.
		ok, credits, enable, terr := d.Checkin(ctx, acc)
		fmt.Printf("TASKLIST: checkedIn=%v credits=%d enable=%v err=%v\n", ok, credits, enable, terr)
	default:
		card, cerr := d.CheckinCard(ctx, acc)
		if cerr != nil {
			fmt.Printf("CARD ERR: %v\n", cerr)
			return
		}
		b, _ := json.MarshalIndent(card, "", " ")
		fmt.Printf("CARD: %s\n", b)
	}
}

func loadCredsFromDB(uid string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, "postgres://bargainproxy@127.0.0.1:55432/bargainproxy")
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	var enc string
	if err := conn.QueryRow(ctx,
		"SELECT creds_enc FROM accounts WHERE channel='autoclaw' AND disabled=false AND uid=$1", uid).Scan(&enc); err != nil {
		return nil, err
	}
	key, err := cryptox.LoadOrCreateKey("data/master.key")
	if err != nil {
		return nil, err
	}
	box, err := cryptox.New(key)
	if err != nil {
		return nil, err
	}
	return box.Open(enc)
}
