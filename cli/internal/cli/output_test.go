package cli

import "testing"

// Every printed count and duration goes through these two. "1 videos" and a
// six-hour mix shown as 0:00 are the faults a reader notices first.
func TestCountAndClockAtTheirEdges(t *testing.T) {
	for n, want := range map[int64]string{0: "0 videos", 1: "1 video", 2: "2 videos"} {
		if got := count(n, "video"); got != want {
			t.Errorf("count(%d) = %q, want %q", n, got, want)
		}
	}
	seconds := func(s int64) *int64 { return &s }
	for _, edge := range []struct {
		seconds *int64
		want    string
	}{
		{nil, ""},
		{seconds(1830), "30:30"},
		{seconds(3599), "59:59"},
		{seconds(3600), "1:00:00"},
		{seconds(21600), "6:00:00"},
	} {
		if got := clock(edge.seconds); got != edge.want {
			t.Errorf("clock(%v) = %q, want %q", edge.seconds, got, edge.want)
		}
	}
}
