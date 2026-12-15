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
	setFullUpdateStatus(s, "更新失敗：空き容量が不足しています")
	if s["phase"] != nil || string(s["result"]) != `"error"` || string(s["message"]) != `"更新失敗：空き容量が不足しています"` {
		t.Fatal(s)
	}
}
