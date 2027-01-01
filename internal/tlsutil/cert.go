package tlsutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	certFileName    = "cert.pem"
	keyFileName     = "key.pem"
	certValidFor    = 365 * 24 * time.Hour
	renewBefore     = 7 * 24 * time.Hour
	notBeforeOffset = 5 * time.Minute
)

// CertPaths holds the resolved filesystem locations for the TLS certificate and key.
type CertPaths struct {
	Dir  string
	Cert string
	Key  string
}

// DefaultCertDir returns ~/.config/droid-mic via os.UserConfigDir().
func DefaultCertDir() (string, error) {
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config dir: %w", err)
	}
	return filepath.Join(cfgDir, "droid-mic"), nil
}

// DetectLANIP returns the preferred local non-loopback IPv4 address.
// Falls back to scanning interfaces (preferring private IPv4), then 127.0.0.1.
func DetectLANIP() (string, error) {
	if ip := detectViaUDP(); ip != nil {
		return ip.String(), nil
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1", nil
	}

	var fallback net.IP
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ip := extractIPv4(addr)
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				continue
			}
			if ip.IsPrivate() {
				return ip.String(), nil
			}
			if fallback == nil {
				fallback = ip
			}
		}
	}
	if fallback != nil {
		return fallback.String(), nil
	}
	return "127.0.0.1", nil
}

func detectViaUDP() net.IP {
	conn, err := net.DialTimeout("udp4", "1.1.1.1:80", 300*time.Millisecond)
	if err != nil {
		return nil
	}
	defer conn.Close()

	udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || udpAddr.IP == nil {
		return nil
	}
	ip := udpAddr.IP.To4()
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return nil
	}
	return ip
}

func extractIPv4(addr net.Addr) net.IP {
	switch v := addr.(type) {
	case *net.IPNet:
		return v.IP.To4()
	case *net.IPAddr:
		return v.IP.To4()
	default:
		return nil
	}
}

// EnsureCert loads an existing self-signed ECDSA P-256 certificate from dir or generates a new one
// if missing, corrupt, near expiry, or missing bindIP / 127.0.0.1 / localhost in its SANs.
func EnsureCert(dir string, bindIP net.IP) (tls.Certificate, CertPaths, error) {
	return ensureCertAt(dir, bindIP, time.Now())
}

func ensureCertAt(dir string, bindIP net.IP, now time.Time) (tls.Certificate, CertPaths, error) {
	if dir == "" {
		return tls.Certificate{}, CertPaths{}, errors.New("certificate directory is required")
	}

	paths := CertPaths{
		Dir:  dir,
		Cert: filepath.Join(dir, certFileName),
		Key:  filepath.Join(dir, keyFileName),
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, paths, fmt.Errorf("create cert dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return tls.Certificate{}, paths, fmt.Errorf("chmod cert dir: %w", err)
	}

	if cert, ok := loadValidCert(paths, bindIP, now); ok {
		return cert, paths, nil
	}

	cert, err := generateAndWriteCert(paths, bindIP, now)
	if err != nil {
		return tls.Certificate{}, paths, err
	}
	return cert, paths, nil
}

func loadValidCert(paths CertPaths, bindIP net.IP, now time.Time) (tls.Certificate, bool) {
	pair, err := tls.LoadX509KeyPair(paths.Cert, paths.Key)
	if err != nil || len(pair.Certificate) == 0 {
		return tls.Certificate{}, false
	}

	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return tls.Certificate{}, false
	}

	if now.Before(leaf.NotBefore) || !now.Add(renewBefore).Before(leaf.NotAfter) {
		return tls.Certificate{}, false
	}

	if !hasRequiredSANs(leaf, bindIP) {
		return tls.Certificate{}, false
	}

	// Ensure existing private key keeps strict permissions.
	_ = os.Chmod(paths.Key, 0o600)
	pair.Leaf = leaf
	return pair, true
}

func hasRequiredSANs(leaf *x509.Certificate, bindIP net.IP) bool {
	if !slices.Contains(leaf.DNSNames, "localhost") {
		return false
	}
	if !containsIP(leaf.IPAddresses, net.IPv4(127, 0, 0, 1)) {
		return false
	}
	if bindIP != nil && !bindIP.IsUnspecified() && !containsIP(leaf.IPAddresses, bindIP) {
		return false
	}
	return true
}

func containsIP(ips []net.IP, target net.IP) bool {
	normalized := normalizeIP(target)
	for _, ip := range ips {
		if normalizeIP(ip).Equal(normalized) {
			return true
		}
	}
	return false
}

func normalizeIP(ip net.IP) net.IP {
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}

func generateAndWriteCert(paths CertPaths, bindIP net.IP, now time.Time) (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("generate ecdsa key: %w", err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("generate serial: %w", err)
	}

	ipSANs := []net.IP{net.IPv4(127, 0, 0, 1)}
	if bindIP != nil && !bindIP.IsUnspecified() {
		norm := normalizeIP(bindIP)
		if !containsIP(ipSANs, norm) {
			ipSANs = append(ipSANs, norm)
		}
	}

	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: "droid-mic",
		},
		NotBefore:             now.Add(-notBeforeOffset),
		NotAfter:              now.Add(certValidFor),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           ipSANs,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("create certificate: %w", err)
	}

	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("marshal private key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	if err := os.WriteFile(paths.Key, keyPEM, 0o600); err != nil {
		return tls.Certificate{}, fmt.Errorf("write key file: %w", err)
	}
	if err := os.Chmod(paths.Key, 0o600); err != nil {
		return tls.Certificate{}, fmt.Errorf("chmod key file: %w", err)
	}
	if err := os.WriteFile(paths.Cert, certPEM, 0o644); err != nil {
		return tls.Certificate{}, fmt.Errorf("write cert file: %w", err)
	}

	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("parse generated key pair: %w", err)
	}
	if leaf, err := x509.ParseCertificate(der); err == nil {
		pair.Leaf = leaf
	}
	return pair, nil
}
