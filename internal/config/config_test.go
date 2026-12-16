package config

import "testing"

func TestParseTypes(t *testing.T) {
	got, err := ParseTypes(" default=4:8, large=8:16 ")
	if err != nil {
		t.Fatal(err)
	}
	if got["default"] != (Size{4, 8}) || got["large"] != (Size{8, 16}) || len(got) != 2 {
		t.Fatalf("got %v", got)
	}
	for _, bad := range []string{"large", "large=8", "large=8:x", "=8:16", "large=0:16", "large=16:8:1"} {
		if _, err := ParseTypes(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}
