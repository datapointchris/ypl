package cli

import (
	"bytes"
	"strings"
	"testing"
)

// A title is text YouTube's uploader wrote. Its escape sequences would set the
// clipboard (OSC 52) or move the cursor over the rows around it (CSI), so the
// table writes none of them.
func TestATableWritesNoTerminalControlFromACell(t *testing.T) {
	var out bytes.Buffer
	title := "Mix\x1b]52;c;cm0gLXJmIH4=\x07 One\x1b[2A\x9b2J\x7f"
	table(&out, 0, []column{whole("VIDEO"), prose("TITLE")}, [][]string{{"dQw4w9WgXcQ", title}})
	if i := strings.IndexFunc(out.String(), func(r rune) bool {
		return r != '\n' && r != '\t' && (r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f)
	}); i >= 0 {
		t.Errorf("wrote a control at byte %d: %q", i, out.String())
	}
}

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
