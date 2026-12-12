package resourceview

import (
	"strconv"
	"strings"
)

// SlotMarker maps a synthetic device ID infix marker to its canonical provider name.
type SlotMarker struct {
	Provider string
	Marker   string
}

// ParseSlotIndex extracts the canonical non-negative decimal slot index from a
// synthetic "<node><marker><index>" device ID. Leading zeroes such as "00" are
// rejected so slot identities match canonical formatting one-to-one.
func ParseSlotIndex(node, marker, deviceID string) (string, bool) {
	if node == "" || marker == "" {
		return "", false
	}
	raw, ok := strings.CutPrefix(deviceID, node+marker)
	if !ok || !isCanonicalNonNegativeDecimal(raw) {
		return "", false
	}
	return raw, true
}

// ParseSlotDeviceID identifies a canonical synthetic slot device ID against
// the supplied markers and returns (provider, node, index, true).
func ParseSlotDeviceID(rawID string, markers []SlotMarker) (provider, node, index string, ok bool) {
	for _, spec := range markers {
		if spec.Marker == "" || spec.Provider == "" {
			continue
		}
		pos := strings.LastIndex(rawID, spec.Marker)
		if pos <= 0 {
			continue
		}
		rawIdx := rawID[pos+len(spec.Marker):]
		if !isCanonicalNonNegativeDecimal(rawIdx) {
			continue
		}
		return spec.Provider, rawID[:pos], rawIdx, true
	}
	return "", "", "", false
}

func isCanonicalNonNegativeDecimal(raw string) bool {
	if raw == "" {
		return false
	}
	idx, err := strconv.Atoi(raw)
	return err == nil && idx >= 0 && strconv.Itoa(idx) == raw
}
