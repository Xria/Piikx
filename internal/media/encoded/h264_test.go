package encoded

import "testing"

func TestH264ProfileLevelAdmitsHighDecodableTools(t *testing.T) {
	for value, level := range map[string]byte{
		"42e01f": 0x1f, "42c034": 0x34, "4d801f": 0x1f, "58c02a": 0x2a, // Constrained Baseline spellings
		"4d001f": 0x1f, "64001f": 0x1f, "640c34": 0x34, "640034": 0x34, // Main and High supersets
	} {
		if got, ok := H264ProfileLevel(value); !ok || got != level {
			t.Fatalf("%s = %#x, %t; want %#x", value, got, ok, level)
		}
	}
	for _, value := range []string{"42001f", "58001f", "6e001f", "7a001f", "f4001f", "", "64001", "6400gg"} {
		if _, ok := H264ProfileLevel(value); ok {
			t.Fatalf("%q was admitted", value)
		}
	}
}
