package main

import (
	"testing"
	"time"
)

func TestParseArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		mode string
	}{
		{nil, "wait"},
		{[]string{"wait"}, "wait"},
		{[]string{"link"}, "link"},
		{[]string{"healthcheck"}, "healthcheck"},
		{[]string{"-dial-timeout", "3s", "link"}, "link"},
		{[]string{"link", "-dial-timeout", "3s"}, "link"},
	} {
		o, err := parseArgs(tc.args)
		if err != nil || o.mode != tc.mode {
			t.Errorf("%q: got %+v, %v", tc.args, o, err)
		}
	}
	o, _ := parseArgs([]string{"link", "-dial-timeout", "3s"})
	if o.dialTimeout != 3*time.Second {
		t.Errorf("dial timeout %v", o.dialTimeout)
	}
	for _, args := range [][]string{{"healthcheck", "extra"}, {"serve"}, {"-nope"}, {"-socket", "/x.sock"}, {"link", "-socket", "/x"}} {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("%q: want an error", args)
		}
	}
}
