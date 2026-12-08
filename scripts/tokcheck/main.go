package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"bargainproxy/internal/cryptox"
)

func main() {
	key, _ := cryptox.LoadOrCreateKey("data/master.key")
	box, _ := cryptox.New(key)
	c, _ := pgx.Connect(context.Background(), "postgres://bargainproxy@127.0.0.1:55432/bargainproxy")
	defer c.Close(context.Background())
	var uid, enc string
	c.QueryRow(context.Background(), "select uid,creds_enc from accounts where channel='autoclaw' and realm='global' limit 1").Scan(&uid, &enc)
	p, _ := box.Open(enc)
	var d map[string]any
	json.Unmarshal(p, &d)
	tok, _ := d["access_token"].(string)
	tok = strings.TrimPrefix(tok, "Bearer ")
	parts := strings.Split(tok, ".")
	fmt.Printf("uid=%s parts=%d\n", uid, len(parts))
	for i, p := range parts {
		if i == 2 {
			fmt.Printf("part2(sig)=%d chars\n", len(p))
			continue
		}
		raw, err := base64.RawURLEncoding.DecodeString(p)
		if err != nil {
			fmt.Printf("part%d decode err: %v\n", i, err)
			continue
		}
		var v any
		if json.Unmarshal(raw, &v) == nil {
			b, _ := json.MarshalIndent(v, "", "  ")
			fmt.Printf("part%d:\n%s\n", i, b)
		}
	}
	if r, ok := d["refresh_token"].(string); ok && r != "" {
		rp := strings.Split(r, ".")
		if len(rp) == 3 {
			raw, _ := base64.RawURLEncoding.DecodeString(rp[1])
			var v any
			if json.Unmarshal(raw, &v) == nil {
				b, _ := json.MarshalIndent(v, "", "  ")
				fmt.Printf("REFRESH payload:\n%s\n", b)
			}
		}
	}
}
