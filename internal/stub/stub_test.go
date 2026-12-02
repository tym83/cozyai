package stub

import (
	"flag"
	"io"
	"testing"
)

func TestMainFlags(t *testing.T) {
	cases := []struct {
		args []string
		want int
	}{
		{[]string{"-version"}, 0},
		{[]string{"-h"}, 0},
		{[]string{"-no-such-flag"}, 2},
	}
	for _, c := range cases {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		if got := Main("t", fs, c.args); got != c.want {
			t.Errorf("%v: exit %d, want %d", c.args, got, c.want)
		}
	}
}
