package adapters

import "testing"

func TestWiFiRSSI(t *testing.T) {
	if n, ok := wifiRSSI("LINKSPEED=54\nRSSI=-64\r\nAVG_RSSI=-66\n"); !ok || n != -64 {
		t.Fatal(n, ok)
	}
	for _, raw := range []string{"FAIL", "AVG_RSSI=-75", "RSSI=0", "RSSI=-255", "RSSI=invalid"} {
		if _, ok := wifiRSSI(raw); ok {
			t.Fatal(raw)
		}
	}
}
