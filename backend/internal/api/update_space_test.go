package api

import (
	"encoding/json"
	"testing"
)

func TestUpdateSpaceFailureOverridesLegacyPending(t *testing.T) {
	s := make(map[string]json.RawMessage)
	setFullUpdateStatus(s, "")
	if string(s["phase"]) != `"applying"` {
		t.Fatal(s)
	}
	s["progress"] = json.RawMessage(`{"stage":"archive"}`)
	s["durationSeconds"] = json.RawMessage("10")
	setFullUpdateStatus(s, "更新失敗：空き容量が不足しています")
	if s["phase"] != nil || s["progress"] != nil || s["durationSeconds"] != nil || string(s["result"]) != `"error"` || string(s["message"]) != `"更新失敗：空き容量が不足しています"` {
		t.Fatal(s)
	}
}
