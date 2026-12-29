package main

import "testing"

func TestNextPatch(t *testing.T) {
	for _, c := range []struct {
		tags []string
		want string
	}{
		{nil, "v0.1.0"},
		{[]string{"v0.9.0", "v0.10.2", "latest"}, "v0.10.3"},
		{[]string{"v1.2.3-rc.1", "v1.2.2"}, "v1.2.3"},
		{[]string{"2.0.0"}, "2.0.1"},
	} {
		if got := nextPatch(c.tags); got != c.want {
			t.Errorf("nextPatch(%v) = %s, want %s", c.tags, got, c.want)
		}
	}
}
