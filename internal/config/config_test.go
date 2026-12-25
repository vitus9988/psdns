package config_test

import (
	"testing"
	"time"

	"github.com/vitus9988/psdns/internal/config"
)

func TestDefault(t *testing.T) {
	c := config.Default()

	tests := []struct {
		name string
		got  any
		want any
	}{
		{"DoHURL", c.DoHURL, "https://1.1.1.1/dns-query"},
		{"DoHBootstrap", c.DoHBootstrap, ""},
		{"DoHHedgeDelay", c.DoHHedgeDelay, 250 * time.Millisecond},
		{"DNSListen", c.DNSListen, "127.0.0.1:53"},
		{"ProxyListen", c.ProxyListen, "127.0.0.1:8080"},
		{"SocksListen", c.SocksListen, "127.0.0.1:1080"},
		{"Frag", c.Frag, config.FragSplit},
		{"FragDelay", c.FragDelay, time.Duration(0)},
		{"Timeout", c.Timeout, 10 * time.Second},
		{"SetSystemProxy", c.SetSystemProxy, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Fatalf("Default().%s = %v, want %v", tt.name, tt.got, tt.want)
			}
		})
	}
	if len(c.DoHFallbacks) != 0 {
		t.Fatalf("Default().DoHFallbacks = %v, want empty", c.DoHFallbacks)
	}
}

// TestFragStrategyConstants pins the string values of the fragmentation
// strategies, since they are parsed from CLI flags and must stay stable.
func TestFragStrategyConstants(t *testing.T) {
	tests := []struct {
		strat config.FragStrategy
		want  string
	}{
		{config.FragNone, "none"},
		{config.FragSplit, "split"},
		{config.FragTLSRecord, "tls-record"},
	}
	for _, tt := range tests {
		if string(tt.strat) != tt.want {
			t.Errorf("strategy %v = %q, want %q", tt.strat, string(tt.strat), tt.want)
		}
	}
}

func TestFragStrategyValid(t *testing.T) {
	for _, s := range []config.FragStrategy{config.FragNone, config.FragSplit, config.FragTLSRecord} {
		if !s.Valid() {
			t.Errorf("FragStrategy(%q).Valid() = false, want true", s)
		}
	}
	for _, s := range []config.FragStrategy{"", "bogus", "SPLIT"} {
		if s.Valid() {
			t.Errorf("FragStrategy(%q).Valid() = true, want false", s)
		}
	}
}

func TestValidateBootstrap(t *testing.T) {
	valid := []string{
		"",
		"1.1.1.1",
		"1.1.1.1:853",
		"2606:4700:4700::1111",
		"[2606:4700:4700::1111]:853",
	}
	for _, bootstrap := range valid {
		if err := config.ValidateBootstrap(bootstrap); err != nil {
			t.Errorf("ValidateBootstrap(%q): %v", bootstrap, err)
		}
	}

	invalid := []string{
		"example.com",
		"example.com:853",
		"1.1.1.1:bad",
		"1.1.1.1:99999",
		"[2606:4700:4700::1111]",
	}
	for _, bootstrap := range invalid {
		if err := config.ValidateBootstrap(bootstrap); err == nil {
			t.Errorf("ValidateBootstrap(%q): expected error", bootstrap)
		}
	}
}

func TestParseDoHList(t *testing.T) {
	got := config.ParseDoHList(" https://1.1.1.1/dns-query, ,https://9.9.9.9/dns-query ")
	want := []string{"https://1.1.1.1/dns-query", "https://9.9.9.9/dns-query"}
	if len(got) != len(want) {
		t.Fatalf("ParseDoHList len = %d, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ParseDoHList[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if got := config.FormatDoHList(want); got != "https://1.1.1.1/dns-query,https://9.9.9.9/dns-query" {
		t.Fatalf("FormatDoHList = %q", got)
	}
	if got := config.ParseDoHList(" , "); len(got) != 0 {
		t.Fatalf("empty ParseDoHList = %v", got)
	}
}
