package core

import (
	"context"
	"net"
	"strings"
	"testing"
)

func TestValidateEgressTargetBlocksPrivateIPs(t *testing.T) {
	t.Setenv("WEBSSH_BLOCK_PRIVATE_TARGETS", "true")
	t.Setenv("WEBSSH_ALLOWED_TARGETS", "")

	blocked := []string{
		"127.0.0.1",
		"::1",
		"10.0.0.1",
		"172.16.0.5",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"fc00::1",
		"fe80::1",
	}
	for _, host := range blocked {
		if _, err := ValidateEgressTarget(context.Background(), host); err == nil {
			t.Fatalf("expected private/internal target %s to be blocked", host)
		}
	}

	ips, err := ValidateEgressTarget(context.Background(), "8.8.8.8")
	if err != nil {
		t.Fatalf("expected public IP 8.8.8.8 to be allowed, got: %v", err)
	}
	if len(ips) != 1 || !ips[0].Equal(net.ParseIP("8.8.8.8")) {
		t.Fatalf("unexpected resolved IPs: %v", ips)
	}
}

func TestValidateEgressTargetAllowlist(t *testing.T) {
	t.Setenv("WEBSSH_BLOCK_PRIVATE_TARGETS", "true")
	t.Setenv("WEBSSH_ALLOWED_TARGETS", "10.0.1.0/24, 8.8.8.8")

	if _, err := ValidateEgressTarget(context.Background(), "10.0.1.42"); err != nil {
		t.Fatalf("expected allowlisted CIDR IP to be permitted, got: %v", err)
	}
	if _, err := ValidateEgressTarget(context.Background(), "8.8.8.8"); err != nil {
		t.Fatalf("expected allowlisted IP to be permitted, got: %v", err)
	}
	if _, err := ValidateEgressTarget(context.Background(), "1.1.1.1"); err == nil || !strings.Contains(err.Error(), "WEBSSH_ALLOWED_TARGETS") {
		t.Fatalf("expected non-allowlisted public IP to be rejected, got: %v", err)
	}
	if _, err := ValidateEgressTarget(context.Background(), "127.0.0.1"); err == nil {
		t.Fatalf("expected non-allowlisted loopback IP to be rejected")
	}
}

func TestBlockPrivateTargetsMalformedFailsClosed(t *testing.T) {
	t.Setenv("WEBSSH_BLOCK_PRIVATE_TARGETS", "not-a-bool")
	if !blockPrivateTargets() {
		t.Fatal("expected malformed WEBSSH_BLOCK_PRIVATE_TARGETS to fail closed")
	}
}
