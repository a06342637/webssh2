package core

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

func TestValidateEgressTargetDefaultsToBlockingPrivateAndLoopback(t *testing.T) {
	t.Setenv("WEBSSH_BLOCK_PRIVATE_TARGETS", "")
	t.Setenv("WEBSSH_ALLOWED_TARGETS", "")
	t.Setenv("WEBSSH_SELF_HOSTS", "")

	blocked := []string{
		"127.0.0.1",
		"127.255.255.254",
		"::1",
		"::ffff:127.0.0.1",
		"0.0.0.0",
		"0.1.2.3",
		"::",
		"10.0.0.1",
		"172.16.0.5",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"fc00::1",
		"fe80::1",
		"localhost",
		"LOCALHOST.",
		"sub.localhost",
		"host.docker.internal",
		"gateway.docker.internal",
	}
	for _, host := range blocked {
		if _, err := ValidateEgressTarget(context.Background(), host); err == nil {
			t.Fatalf("expected private/self target %s to be blocked by default", host)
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
	t.Setenv("WEBSSH_ALLOWED_TARGETS", "10.0.1.0/24, 8.8.8.8, 127.0.0.1, ::1")
	t.Setenv("WEBSSH_SELF_HOSTS", "")

	if _, err := ValidateEgressTarget(context.Background(), "10.0.1.42"); err != nil {
		t.Fatalf("expected non-self allowlisted CIDR IP to be permitted, got: %v", err)
	}
	if _, err := ValidateEgressTarget(context.Background(), "8.8.8.8"); err != nil {
		t.Fatalf("expected allowlisted IP to be permitted, got: %v", err)
	}
	if _, err := ValidateEgressTarget(context.Background(), "1.1.1.1"); err == nil || !strings.Contains(err.Error(), "WEBSSH_ALLOWED_TARGETS") {
		t.Fatalf("expected non-allowlisted public IP to be rejected, got: %v", err)
	}
	// Self/loopback targets MUST stay blocked even if explicitly listed in WEBSSH_ALLOWED_TARGETS.
	for _, self := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1"} {
		_, err := ValidateEgressTarget(context.Background(), self)
		if !errors.Is(err, ErrSelfTargetBlocked) {
			t.Fatalf("expected %s to fail with ErrSelfTargetBlocked despite allowlist, got: %v", self, err)
		}
	}
}

func TestSelfTargetBlockedEvenWhenPrivateBlockingDisabled(t *testing.T) {
	t.Setenv("WEBSSH_BLOCK_PRIVATE_TARGETS", "false")
	t.Setenv("WEBSSH_ALLOWED_TARGETS", "")
	t.Setenv("WEBSSH_SELF_HOSTS", "138.2.13.40, 2001:db9::10/128, webssh.example.com")

	prevDetected := getDetectedSelfIPs()
	setDetectedSelfIPs([]net.IP{net.ParseIP("198.51.100.77"), net.ParseIP("8.8.4.4")})
	t.Cleanup(func() { setDetectedSelfIPs(prevDetected) })

	ctx := WithEgressRequestContext(
		context.Background(),
		"panel.myhost.example:8443",
		&net.TCPAddr{IP: net.ParseIP("9.9.9.9"), Port: 8008},
	)

	mustBlock := []string{
		"127.0.0.1",
		"::1",
		"::ffff:127.0.0.1",
		"0.0.0.0",
		"localhost",
		"host.docker.internal",
		"138.2.13.40",
		"::ffff:138.2.13.40",
		"2001:db9::10",
		"webssh.example.com",
		"WEBSSH.EXAMPLE.COM.",
		"8.8.4.4", // auto-detected host public IP
		"9.9.9.9", // request local socket IP
		"panel.myhost.example",
	}
	for _, target := range mustBlock {
		_, err := ValidateEgressTarget(ctx, target)
		if !errors.Is(err, ErrSelfTargetBlocked) {
			t.Fatalf("expected self target %q to be unconditionally blocked with ErrSelfTargetBlocked, got: %v", target, err)
		}
	}

	// Non-self public IP remains allowed.
	if _, err := ValidateEgressTarget(ctx, "1.1.1.1"); err != nil {
		t.Fatalf("expected unrelated public IP 1.1.1.1 to be allowed, got: %v", err)
	}
}

func TestBlockPrivateTargetsMalformedFailsClosed(t *testing.T) {
	t.Setenv("WEBSSH_BLOCK_PRIVATE_TARGETS", "not-a-bool")
	if !blockPrivateTargets() {
		t.Fatal("expected malformed WEBSSH_BLOCK_PRIVATE_TARGETS to fail closed")
	}
	t.Setenv("WEBSSH_BLOCK_PRIVATE_TARGETS", "")
	if !blockPrivateTargets() {
		t.Fatal("expected empty WEBSSH_BLOCK_PRIVATE_TARGETS to default to true")
	}
}
