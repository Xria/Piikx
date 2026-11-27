package encoded

import "encoding/hex"

// H264ProfileLevel recognizes the forwarded coding-tool envelope: the three
// RFC 6184 Table 5 spellings of Constrained Baseline and their Main and High
// supersets. Plain Baseline/Extended tools and High 10/4:2:2/4:4:4 profiles are
// outside it. Callers own their permitted level range.
func H264ProfileLevel(value string) (byte, bool) {
	if len(value) != 6 {
		return 0, false
	}
	profile, err := hex.DecodeString(value)
	if err != nil {
		return 0, false
	}
	supported := (profile[0] == 0x42 && profile[1]&0x4f == 0x40) ||
		(profile[0] == 0x58 && profile[1]&0xcf == 0xc0) ||
		profile[0] == 0x4d || profile[0] == 0x64
	return profile[2], supported
}
