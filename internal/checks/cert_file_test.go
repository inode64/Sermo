package checks

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"sermo/internal/severity"
)

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func certForPath(path string) *certCheck {
	return &certCheck{name: "c", path: path}
}

func makeCertPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(12345),
		Subject:      pkix.Name{CommonName: "api.example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(60 * 24 * time.Hour),
		DNSNames:     []string{"api.example.com"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func makeCSRPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: "csr.example.com"},
		DNSNames: []string{"csr.example.com"},
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func makeRSAKeyPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func makeECKeyPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
}

func makePKCS8PEM(t *testing.T) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func makePKIXPubPEM(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func makeOpenSSHPrivPEM(t *testing.T) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block)
}

func makeOpenSSHPub(t *testing.T) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return ssh.MarshalAuthorizedKey(signer.PublicKey())
}

func TestCertFileFormats(t *testing.T) {
	cases := []struct {
		name     string
		gen      func(*testing.T) []byte
		wantKind string
		wantAlgo string // expected public_key_algorithm
		expiry   bool
	}{
		{"certificate", makeCertPEM, "certificate", "RSA", true},
		{"csr", makeCSRPEM, "certificate_request", "RSA", false},
		{"rsa_pkcs1", makeRSAKeyPEM, "private_key", "RSA", false},
		{"ec", makeECKeyPEM, "private_key", "ECDSA", false},
		{"pkcs8_ed25519", makePKCS8PEM, "private_key", "Ed25519", false},
		{"pkix_public", makePKIXPubPEM, "public_key", "RSA", false},
		{"openssh_private", makeOpenSSHPrivPEM, "openssh_private_key", "Ed25519", false},
		{"openssh_public", makeOpenSSHPub, "openssh_public_key", "ssh-ed25519", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTemp(t, tc.name, tc.gen(t))
			res := certForPath(path).Run(context.Background())
			if !res.OK {
				t.Fatalf("healthy %s should pass: %q", tc.name, res.Message)
			}
			if got := res.Data["kind"]; got != tc.wantKind {
				t.Errorf("kind = %v, want %v", got, tc.wantKind)
			}
			if got := res.Data["public_key_algorithm"]; got != tc.wantAlgo {
				t.Errorf("public_key_algorithm = %v, want %v", got, tc.wantAlgo)
			}
			if fp, ok := res.Data["fingerprint"].(string); !ok || fp == "" {
				t.Errorf("fingerprint missing: %v", res.Data["fingerprint"])
			}
			if tc.expiry {
				if _, ok := res.Data["days_left"].(int); !ok {
					t.Errorf("certificate should expose days_left: %v", res.Data["days_left"])
				}
			} else if _, present := res.Data["days_left"]; present {
				t.Errorf("non-certificate should not expose days_left")
			}
		})
	}
}

func TestCertFileMissingIsAlert(t *testing.T) {
	res := certForPath(filepath.Join(t.TempDir(), "nope.pem")).Run(context.Background())
	if res.OK {
		t.Fatalf("a missing file must fail: %q", res.Message)
	}
}

func TestCertFilePEMBundle(t *testing.T) {
	now := time.Now()
	key := makeRSAKeyPEM(t)
	certificate := func(before, after time.Time) []byte {
		cert := mustSelfSigned(t, before, after)
		return pem.EncodeToMemory(&pem.Block{Type: certPEMTypeCertificate, Bytes: cert.Raw})
	}
	healthy := certificate(now.Add(-time.Hour), now.Add(60*24*time.Hour))
	expiring := certificate(now.Add(-time.Hour), now.Add(10*24*time.Hour))
	expired := certificate(now.Add(-48*time.Hour), now.Add(-time.Hour))
	future := certificate(now.Add(time.Hour), now.Add(60*24*time.Hour))
	invalid := pem.EncodeToMemory(&pem.Block{Type: certPEMTypeCertificate, Bytes: []byte("invalid")})
	cases := []struct {
		name    string
		blocks  [][]byte
		ok      bool
		grade   severity.Level
		message string
	}{
		{name: "key before healthy certificate", blocks: [][]byte{key, healthy}, ok: true},
		{name: "key before expiring certificate", blocks: [][]byte{key, expiring}, grade: severity.Warning, message: "expires in"},
		{name: "key before expired certificate", blocks: [][]byte{key, expired}, grade: severity.Critical, message: "expired"},
		{name: "key before future certificate", blocks: [][]byte{key, future}, grade: severity.Critical, message: "not yet valid"},
		{name: "certificate before key", blocks: [][]byte{expiring, key}, grade: severity.Warning, message: "expires in"},
		{name: "first certificate in chain", blocks: [][]byte{key, expired, healthy}, grade: severity.Critical, message: "expired"},
		{name: "request before certificate", blocks: [][]byte{makeCSRPEM(t), expiring}, grade: severity.Warning, message: "expires in"},
		{name: "invalid certificate after key", blocks: [][]byte{key, invalid, healthy}, message: "parse X.509 certificate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var data []byte
			for _, block := range tc.blocks {
				data = append(data, block...)
			}
			check := certForPath(writeTemp(t, "bundle.pem", data))
			check.expiresInDays = 15
			res := check.Run(context.Background())
			if res.OK != tc.ok || !strings.Contains(res.Message, tc.message) {
				t.Fatalf("Run() = %+v, want OK=%v and message containing %q", res, tc.ok, tc.message)
			}
			if tc.grade.Valid() && res.Severity != tc.grade {
				t.Errorf("severity = %v, want %v", res.Severity, tc.grade)
			}
			if tc.message != "parse X.509 certificate" {
				if res.Data[DataKeyKind] != certKindCertificate || res.Data[DataKeyNotAfter] == nil {
					t.Errorf("certificate validity missing from bundle result: %+v", res.Data)
				}
			}
		})
	}
}

// The key is what the change conditions watch, also in the file openssl ecparam
// -genkey writes, which names the curve in a block of its own first.
func TestCertFileKeyChange(t *testing.T) {
	curve := pem.EncodeToMemory(&pem.Block{Type: "EC PARAMETERS", Bytes: []byte{0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07}})
	for _, tc := range []struct {
		name          string
		before, after []byte
		algorithm     bool // watch the algorithm instead of the content
		ok            bool
		message       string
	}{
		{name: "replaced after its curve", before: slices.Concat(curve, makeECKeyPEM(t)), after: slices.Concat(curve, makeECKeyPEM(t)), message: "certificate changed"},
		{name: "another algorithm", before: makeRSAKeyPEM(t), after: makeECKeyPEM(t), algorithm: true, message: "key algorithm RSA -> ECDSA"},
		{name: "same algorithm", before: makeECKeyPEM(t), after: makeECKeyPEM(t), algorithm: true, ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTemp(t, "server.key", tc.before)
			check := certForPath(path)
			check.onAlgoChange, check.onChange = tc.algorithm, !tc.algorithm
			if res := check.Run(t.Context()); !res.OK {
				t.Fatalf("first cycle primes, should be ok: %s", res.Message)
			}
			if err := os.WriteFile(path, tc.after, 0o600); err != nil {
				t.Fatal(err)
			}
			if res := check.Run(t.Context()); res.OK != tc.ok || res.Unavailable || !strings.Contains(res.Message, tc.message) {
				t.Fatalf("after the replacement = %+v, want ok=%t and %q", res, tc.ok, tc.message)
			}
		})
	}
}

func TestCertFileGarbageIsAlert(t *testing.T) {
	path := writeTemp(t, "garbage", []byte("not a certificate or key\n"))
	res := certForPath(path).Run(context.Background())
	if res.OK {
		t.Fatalf("unparseable material must fail: %q", res.Message)
	}
}

func TestParseCertMaterialInvalidPEMAddsFormatContext(t *testing.T) {
	cases := []struct {
		name      string
		blockType string
		want      string
	}{
		{name: "certificate", blockType: certPEMTypeCertificate, want: "parse X.509 certificate"},
		{name: "certificate request", blockType: certPEMTypeCertificateRequest, want: "parse X.509 certificate request"},
		{name: "pkcs1 private key", blockType: certPEMTypeRSAPrivateKey, want: "parse PKCS#1 private key"},
		{name: "ec private key", blockType: certPEMTypeECPrivateKey, want: "parse EC private key"},
		{name: "pkcs8 private key", blockType: certPEMTypePrivateKey, want: "parse PKCS#8 private key"},
		{name: "pkix public key", blockType: certPEMTypePublicKey, want: "parse PKIX public key"},
		{name: "openssh private key", blockType: certPEMTypeOpenSSHPrivateKey, want: "parse OpenSSH private key"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := pem.EncodeToMemory(&pem.Block{Type: tc.blockType, Bytes: []byte("invalid")})
			_, err := parseCertMaterial(data)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("parseCertMaterial() error = %v, want context %q", err, tc.want)
			}
		})
	}
}

func TestBuildCertPathSource(t *testing.T) {
	built, warns := Build(map[string]any{
		"f": map[string]any{"type": "cert", "path": "/etc/ssl/cert.pem"},
	}, Deps{})
	if len(warns) != 0 || len(built) != 1 {
		t.Fatalf("path cert check should build: warns=%v built=%d", warns, len(built))
	}
	if _, warns := Build(map[string]any{
		"f": map[string]any{"type": "cert", "host": "x", "path": "/etc/ssl/cert.pem"},
	}, Deps{}); len(warns) == 0 {
		t.Fatal("host and path together must warn (mutually exclusive)")
	}
}
