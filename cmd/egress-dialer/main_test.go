package main

import (
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/srtab/daiv-sandbox/internal/dialer"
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
	for _, args := range [][]string{{"healthcheck", "extra"}, {"serve"}, {"-nope"}, {"-socket", "/x.sock"}, {"link", "-socket", "/x"},
		{"-allow=10.0.0.0/33", "link"}, {"-internal=nowhere", "link"}} {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("%q: want an error", args)
		}
	}
}

func TestParseArgsReadsFilterFlags(t *testing.T) {
	for _, want := range []dialer.Filter{{}, {
		Internal: []netip.Prefix{netip.MustParsePrefix("192.0.2.7/32"), netip.MustParsePrefix("2001:db8::/64")},
		Allow:    []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16")},
	}} {
		o, err := parseArgs(append(want.Flags(), "link"))
		if err != nil || o.mode != "link" || !reflect.DeepEqual(o.filter, want) {
			t.Errorf("%q: got %+v, %v; want %+v", want.Flags(), o, err, want)
		}
	}
}
