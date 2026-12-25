package modem

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestAPNDefaultRepair(t *testing.T) {
	const route = "default via 192.0.2.1 dev wlan0 proto 186 metric 501"
	wifi := nativeAPNWiFiState{"COMPLETED", "fixture", "2", "192.0.2.9"}
	before := nativeAPNNetworkBaseline{wifi: wifi, stock: "stable", prefix: "192.0.2.9/24", defaultRoute: strings.Fields(route), hotspot: &nativeAPNHotspotBaseline{}}
	for _, tc := range []struct {
		name, initial string
		wantAdds      int
		ok            bool
	}{
		{"preserved", route, 0, true},
		{"missing", "", 1, true},
		{"dhcp-race", "", 1, true},
		{"readback-missing", "", 1, false},
		{"different-sta", "", 0, false},
		{"different-stock", "", 0, false},
		{"different-address", "", 0, false},
		{"lost-hotspot", "", 1, false},
		{"competing", "default dev usb0.1", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := tc.initial
			adds := 0
			d := nativeAPNRouteIO{
				stock: func(context.Context) (string, error) {
					if tc.name == "different-stock" {
						return "", nil
					}
					return before.stock, nil
				},
				wifi: func(context.Context) (nativeAPNWiFiState, error) {
					v := wifi
					if tc.name == "different-sta" {
						v.id = "3"
					}
					return v, nil
				},
				hotspot: func(context.Context) (nativeAPNHotspotBaseline, error) {
					if tc.name == "lost-hotspot" {
						return nativeAPNHotspotBaseline{}, errors.New("offline")
					}
					return *before.hotspot, nil
				},
				command: func(_ context.Context, bin string, args ...string) (string, error) {
					if bin != "/sbin/ip" {
						t.Fatal(bin)
					}
					switch strings.Join(args, " ") {
					case "-o -4 address show dev wlan0":
						if tc.name == "different-address" {
							return "2: wlan0 inet 192.0.2.10/24", nil
						}
						return "2: wlan0 inet " + before.prefix, nil
					case "-4 route show table main default":
						return current, nil
					case "-4 route add " + route:
						adds++
						if tc.name != "readback-missing" {
							current = route
						}
						if tc.name == "dhcp-race" {
							return "", errors.New("exists")
						}
						return "", nil
					default:
						t.Fatal("unexpected route operation")
						return "", nil
					}
				},
			}
			status, err := restoreAPNRoute(t.Context(), before, d)
			if (err == nil) != tc.ok || adds != tc.wantAdds || tc.ok && current != route || tc.wantAdds == 1 && tc.ok && status != "restored" {
				t.Fatal(status, err, adds)
			}
		})
	}
}
