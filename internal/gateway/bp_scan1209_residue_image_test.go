// 2026-12-09 上游巡检：DSML 只剩闭标签的残片必须按「无标记」处理交给续写
// 救援（misakano bea4d533, issue #346），以及带图请求不得路由到纯文本模型。
package gateway

import (
	"strings"
	"testing"

	"bargainproxy/internal/router"
)

const residueOnlyText = "\n</｜｜DSML｜｜ invoke>\n</｜｜DSML｜｜ calls>"

func TestScan1209DsmlResidueOnlyIsNotACompleteBlock(t *testing.T) {
	if !markupResidueOnly(residueOnlyText) {
		t.Fatal("closing tags alone must be recognised as residue")
	}
	if got := toolCallMarkupState(residueOnlyText); got != markupNone {
		t.Fatalf("state = %v, want markupNone (the client cannot execute closing tags)", got)
	}
	if markupResidueOnly("我先看文件，然后调用 </｜｜DSML｜｜ calls>") {
		t.Fatal("residue detection must not fire when prose surrounds the tags")
	}
	if got := toolCallMarkupState("<｜｜DSML｜｜ calls>\nparams\n</｜｜DSML｜｜ calls>"); got != markupComplete {
		t.Fatalf("a closed block with a body stays complete, got %v", got)
	}
}

func TestScan1209DsmlResidueTriggersARedoCallRescue(t *testing.T) {
	req := agentReq(true, 0)
	cont, why, ok := stopRescuePlan("workbuddy", req, stopLedger(residueOnlyText), stopResp(residueOnlyText), 0)
	if !ok || cont == nil {
		t.Fatalf("residue-only reply must earn one redo-call continuation (ok=%v why=%q)", ok, why)
	}
	nudge := cont.Messages[len(cont.Messages)-1]
	text := ""
	for _, p := range nudge.Content {
		text += p.Text
	}
	if !strings.Contains(text, "工具调用") {
		t.Fatalf("the nudge must ask for the call again, got %q", text)
	}
	if _, _, ok := stopRescuePlan("workbuddy", req, stopLedger("好的，已完成。"), stopResp("好的，已完成。"), 0); ok {
		t.Fatal("a finished reply must not be rescued")
	}
}

func TestScan1209ImageBindingFilter(t *testing.T) {
	textOnly := router.Binding{Channel: "workbuddy", UpstreamModel: "glm-5.3"}
	imageOK := router.Binding{Channel: "workbuddy", UpstreamModel: "deepseek-v4.1-flash"}
	unknown := router.Binding{Channel: "workbuddy", UpstreamModel: "a-model-nobody-listed"}
	if bindingReadsImages("glm-5.3", textOnly) {
		t.Fatal("glm-5.3 is catalogued as text-only and must be filtered for an image request")
	}
	if !bindingReadsImages("deepseek-v4.1-flash", imageOK) {
		t.Fatal("an image-capable model must stay in the candidate list")
	}
	if !bindingReadsImages("a-model-nobody-listed", unknown) {
		t.Fatal("an unknown model must fail OPEN (never blocked by missing metadata)")
	}
}
