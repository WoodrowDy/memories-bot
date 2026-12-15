package brain

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/WoodrowDy/memories-wiki-bot/internal/wikiwrite"
)

// 작업 E — 이벤트 ID가 brain을 지나 쓰기 경계까지 간다.
func TestRequestIDReachesTheWriter(t *testing.T) {
	b, w := writingBrain(nil)
	if _, err := b.runTool(context.Background(), "propose_note", json.RawMessage(goodPropose),
		Ask{Text: "이거 올려줘", File: file("g.md", attachedFile), RequestID: "Ev0E0001"}); err != nil {
		t.Fatal(err)
	}
	if len(w.got) != 1 || w.got[0].RequestID != "Ev0E0001" {
		t.Fatalf("writer got %+v; want one proposal carrying RequestID Ev0E0001", w.got)
	}
}

// The request ID is routing data for the writer, not something the model reads.
func TestRequestIDIsNotInThePrompt(t *testing.T) {
	a := Ask{Text: "질문", RequestID: "Ev0E0SECRETLESS"}
	if strings.Contains(a.prompt(), "Ev0E0SECRETLESS") {
		t.Error("request ID leaked into the model prompt")
	}
}

// 같은 요청이 다시 와서 기존 PR을 돌려받았을 때, 모델에게 "새로 열었다"고 말하지 않는다.
func TestDuplicateOutcomeIsNotReportedAsANewPR(t *testing.T) {
	for _, tc := range []struct {
		state, want string
	}{
		{"open", "이미 열어 둔 PR"},
		{"closed", "이미 닫혀"},
	} {
		b, w := writingBrain(nil)
		w.res.Outcome, w.res.State = wikiwrite.OutcomeDuplicate, tc.state
		out, err := b.runTool(context.Background(), "propose_note", json.RawMessage(goodPropose),
			Ask{Text: "이거 올려줘", File: file("g.md", attachedFile), RequestID: "Ev0E0002"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "PR을 열었어요") || !strings.Contains(out, tc.want) {
			t.Errorf("state %s: tool output %s; want it to say %q", tc.state, out, tc.want)
		}
	}
}
