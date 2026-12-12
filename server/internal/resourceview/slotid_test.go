package resourceview

import "testing"

func TestParseSlotIndex(t *testing.T) {
	for _, tc := range []struct {
		name     string
		node     string
		marker   string
		deviceID string
		want     string
		ok       bool
	}{
		{name: "slot zero", node: "worker-1", marker: "-card-", deviceID: "worker-1-card-0", want: "0", ok: true},
		{name: "multi digit slot", node: "worker-a-1", marker: "-slot-", deviceID: "worker-a-1-slot-12", want: "12", ok: true},
		{name: "rejects leading zero", node: "worker-1", marker: "-card-", deviceID: "worker-1-card-00", ok: false},
		{name: "rejects leading zero non-zero", node: "worker-1", marker: "-card-", deviceID: "worker-1-card-01", ok: false},
		{name: "rejects empty index", node: "worker-1", marker: "-card-", deviceID: "worker-1-card-", ok: false},
		{name: "rejects non-digit", node: "worker-1", marker: "-card-", deviceID: "worker-1-card-1a", ok: false},
		{name: "rejects wrong node", node: "worker-2", marker: "-card-", deviceID: "worker-1-card-0", ok: false},
		{name: "rejects empty node", node: "", marker: "-card-", deviceID: "-card-0", ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseSlotIndex(tc.node, tc.marker, tc.deviceID)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("ParseSlotIndex(%q, %q, %q) = (%q, %t), want (%q, %t)", tc.node, tc.marker, tc.deviceID, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestParseSlotDeviceID(t *testing.T) {
	markers := []SlotMarker{
		{Provider: "Alpha", Marker: "-alpha-slot-"},
		{Provider: "Beta", Marker: "-beta-"},
	}
	for _, tc := range []struct {
		name         string
		rawID        string
		wantProvider string
		wantNode     string
		wantIdx      string
		ok           bool
	}{
		{name: "alpha slot", rawID: "node-a-alpha-slot-0", wantProvider: "Alpha", wantNode: "node-a", wantIdx: "0", ok: true},
		{name: "beta slot with repeated marker in node", rawID: "beta-1-beta-3", wantProvider: "Beta", wantNode: "beta-1", wantIdx: "3", ok: true},
		{name: "rejects leading zero", rawID: "node-a-beta-00", ok: false},
		{name: "rejects ordinary UUID", rawID: "GPU-1234-5678", ok: false},
		{name: "rejects missing node", rawID: "-beta-0", ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, node, idx, ok := ParseSlotDeviceID(tc.rawID, markers)
			if ok != tc.ok || p != tc.wantProvider || node != tc.wantNode || idx != tc.wantIdx {
				t.Fatalf("ParseSlotDeviceID(%q) = (%q, %q, %q, %t), want (%q, %q, %q, %t)", tc.rawID, p, node, idx, ok, tc.wantProvider, tc.wantNode, tc.wantIdx, tc.ok)
			}
		})
	}
}
