package ensemble

import (
	"strings"
	"testing"

	"github.com/jystringfellow/kapellmeister/internal/loop"
)

func TestCalledPartRequiresAChairAndCanSeatSeveral(t *testing.T) {
	score := loop.Score{Parts: []loop.Part{{Name: "lead"}, {Name: "critic"}}, Steps: []loop.ScoreStep{{Name: "lead", Part: "lead", Kind: loop.KindProduce, Calls: []string{"critic"}}}}
	lead := Member{Part: "lead", Name: "lead"}
	if _, err := ChairsFor(score, []Member{lead}); err == nil || !strings.Contains(err.Error(), "critic") {
		t.Fatalf("missing critic: %v", err)
	}
	chairs, err := ChairsFor(score, []Member{lead, {Part: "critic", Name: "one"}, {Part: "critic", Name: "two"}})
	if err != nil || len(chairs.Of("critic")) != 2 {
		t.Fatalf("chairs = %+v, err = %v", chairs, err)
	}
}
