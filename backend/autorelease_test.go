package main

import (
	"reflect"
	"testing"
	"time"
)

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

func TestNoChecksOK(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		since time.Time
		want  bool
	}{
		"just pushed":    {now.Add(-10 * time.Second), false},
		"after a minute": {now.Add(-61 * time.Second), true},
		"zero time":      {time.Time{}, false},
	} {
		if got := noChecksOK(c.since, now); got != c.want {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
}

func TestHelmArgs(t *testing.T) {
	args, err := helmArgs(`helm upgrade rel oci://ghcr.io/o/charts/c --version <tag> --namespace ns -f ".uploaded/my values.yaml"`, "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"upgrade", "rel", "oci://ghcr.io/o/charts/c", "--version", "1.2.3", "--namespace", "ns", "-f", ".uploaded/my values.yaml"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("got %q", args)
	}
	for _, bad := range []string{"", "kubectl delete ns x", "helm install a b", "helm upgrade a", `helm upgrade a b "c`} {
		if _, err := helmArgs(bad, "v1.0.0"); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}
