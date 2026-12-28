package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestFluxHostInfoUsesNodeAddress(t *testing.T) {
	info := parseFluxHostInfo(strings.NewReader(`{"status":"success","data":{"appName":"portfolioapp", "ip":"212.127.178.119"}}`))
	if info.AppName != "portfolioapp" || info.IP != "212.127.178.119" {
		t.Fatalf("unexpected host info: %+v", info)
	}
	for _, response := range []string{
		`{"status":"error","data":{"ip":"82.221.101.5"}}`,
		`{"status":"success","data":{"ip":"172.17.0.2"}}`,
		`{"status":"success","data":{"ip":"invalid"}}`,
	} {
		if got := parseFluxHostInfo(strings.NewReader(response)); got.IP != "" {
			t.Fatalf("accepted invalid address %q", got.IP)
		}
	}
}

func TestDiscoverHostInfoAppNameRetriesUntilAvailable(t *testing.T) {
	original := hostInfoAppNameProbe
	t.Cleanup(func() { hostInfoAppNameProbe = original })

	attempts := 0
	hostInfoAppNameProbe = func(context.Context) string {
		attempts++
		if attempts == 3 {
			return "n8nstarter1786476319764"
		}
		return ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got := discoverHostInfoAppName(ctx, time.Millisecond, time.Millisecond)
	if got != "n8nstarter1786476319764" {
		t.Fatalf("app name = %q", got)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}
