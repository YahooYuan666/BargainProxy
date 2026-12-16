// 2026-12-16 上游巡检 P2-12：14401 后把该逻辑媒体模型在本 realm 标 gone
// 30 分钟，/v1/media/models 与 CapabilityModels 不再列出。
package media

import (
	"testing"
	"time"
)

func TestScan1216MediaGoneTTLAndRealm(t *testing.T) {
	ResetGone()
	t.Cleanup(ResetGone)

	if IsGone("hunyuan-image-alpha", "cn") {
		t.Fatal("nothing marked yet")
	}
	MarkGone("hunyuan-image-alpha", "cn")
	if !IsGone("hunyuan-image-alpha", "cn") {
		t.Fatal("marked cn model must be gone")
	}
	if IsGone("hunyuan-image-alpha", "global") {
		t.Fatal("realm isolation broken: global must not be marked")
	}
	if IsGone("other-model", "cn") {
		t.Fatal("another model must not be affected")
	}

	var target Model
	for _, m := range Catalog() {
		if m.ID == "hunyuan-image-alpha" {
			target = m
			break
		}
	}
	if target.ID == "" {
		t.Skip("catalog fixture missing")
	}
	if !ModelGone(target) {
		t.Fatal("the marked logical model must read as gone")
	}
	for _, id := range CapabilityModels("image", "prompt") {
		if id == "hunyuan-image-alpha" {
			t.Fatal("CapabilityModels still lists the gone model")
		}
	}

	// Expired entries stop counting.
	modelGoneMu.Lock()
	modelGone["hunyuan-image-alpha|cn"] = time.Now().Add(-time.Second)
	modelGoneMu.Unlock()
	if IsGone("hunyuan-image-alpha", "cn") {
		t.Fatal("an expired TTL entry must not count")
	}
}
