package tlsutil

import (
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEnsureCertGenerateAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "droid-mic")
	bindIP := net.ParseIP("192.168.1.42")
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	cert, paths, err := ensureCertAt(dir, bindIP, now)
	if err != nil {
		t.Fatalf("ensureCertAt failed: %v", err)
	}

	dirInfo, err := os.Stat(paths.Dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("dir perm = %o, want 0700", got)
	}

	keyInfo, err := os.Stat(paths.Key)
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if got := keyInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("key perm = %o, want 0600", got)
	}

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatalf("parse leaf: %v", err)
	}
	if !hasRequiredSANs(leaf, bindIP) {
		t.Fatalf("missing required SANs: dns=%v ips=%v", leaf.DNSNames, leaf.IPAddresses)
	}
}

func TestEnsureCertReuseAndRegenerateOnIPChange(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "droid-mic")
	ip1 := net.ParseIP("192.168.1.10")
	ip2 := net.ParseIP("192.168.1.20")
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	cert1, _, err := ensureCertAt(dir, ip1, now)
	if err != nil {
		t.Fatalf("first cert: %v", err)
	}
	serial1 := cert1.Leaf.SerialNumber

	// Same IP and still valid -> must reuse.
	certReuse, _, err := ensureCertAt(dir, ip1, now.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("reuse cert: %v", err)
	}
	if certReuse.Leaf.SerialNumber.Cmp(serial1) != 0 {
		t.Fatalf("expected cert reuse, got new serial %s != %s", certReuse.Leaf.SerialNumber, serial1)
	}

	// New IP missing from SAN -> must regenerate.
	cert2, _, err := ensureCertAt(dir, ip2, now.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("regen cert for new IP: %v", err)
	}
	if cert2.Leaf.SerialNumber.Cmp(serial1) == 0 {
		t.Fatalf("expected regenerated cert for new IP, got same serial")
	}
	if !hasRequiredSANs(cert2.Leaf, ip2) {
		t.Fatalf("regenerated cert missing new IP %s", ip2)
	}
}

func TestEnsureCertRegenerateWhenNearExpiry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "droid-mic")
	ip := net.ParseIP("10.0.0.5")
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	cert1, _, err := ensureCertAt(dir, ip, now)
	if err != nil {
		t.Fatalf("initial cert: %v", err)
	}

	// Advance to within renewBefore (7d) of expiry.
	nearExpiry := cert1.Leaf.NotAfter.Add(-3 * 24 * time.Hour)
	cert2, _, err := ensureCertAt(dir, ip, nearExpiry)
	if err != nil {
		t.Fatalf("regen near expiry: %v", err)
	}
	if cert2.Leaf.SerialNumber.Cmp(cert1.Leaf.SerialNumber) == 0 {
		t.Fatalf("expected cert regeneration when near expiry")
	}
}

func TestEnsureCertRegenerateWhenCorrupt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "droid-mic")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, certFileName), []byte("not a cert"), 0o644); err != nil {
		t.Fatalf("write corrupt cert: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, keyFileName), []byte("not a key"), 0o600); err != nil {
		t.Fatalf("write corrupt key: %v", err)
	}

	ip := net.ParseIP("192.168.0.15")
	cert, _, err := ensureCertAt(dir, ip, time.Now())
	if err != nil {
		t.Fatalf("expected regeneration from corrupt files, got: %v", err)
	}
	if !hasRequiredSANs(cert.Leaf, ip) {
		t.Fatalf("regenerated cert missing required SANs")
	}
}
