package checks

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"sermo/internal/cfgval"
	"sermo/internal/conn"
	"sermo/internal/hostfs"
	"sermo/internal/severity"
	"sermo/internal/units"
)

const (
	certKindCertificate        = "certificate"
	certKindCertificateRequest = "certificate_request"
	certKindPrivateKey         = "private_key"
	certKindPublicKey          = "public_key"
	certKindOpenSSHPrivateKey  = "openssh_private_key"
	certKindOpenSSHPublicKey   = "openssh_public_key"

	certPEMTypeCertificate           = "CERTIFICATE"
	certPEMTypeCertificateRequest    = "CERTIFICATE REQUEST"
	certPEMTypeNewCertificateRequest = "NEW CERTIFICATE REQUEST"
	certPEMTypeRSAPrivateKey         = "RSA PRIVATE KEY"
	certPEMTypeECPrivateKey          = "EC PRIVATE KEY"
	certPEMTypePrivateKey            = "PRIVATE KEY"
	certPEMTypePublicKey             = "PUBLIC KEY"
	certPEMTypeOpenSSHPrivateKey     = "OPENSSH PRIVATE KEY"

	keyAlgorithmRSA      = "RSA"
	keyAlgorithmECDSA    = "ECDSA"
	keyAlgorithmEd25519  = "Ed25519"
	ed25519KeyBits       = 256
	certSerialNumberBase = 16
)

// CertSample is one observation of TLS material — a leaf certificate read from a
// live endpoint, or a certificate/request/key parsed from a local file. Fields
// that do not apply to the material's kind are left zero (e.g. a private key has
// no NotAfter or Issuer).
type CertSample struct {
	Kind               string // certificate, certificate_request, private_key, public_key, openssh_private_key, openssh_public_key, …
	NotBefore          time.Time
	NotAfter           time.Time
	SignatureAlgorithm string
	PublicKeyAlgorithm string
	KeyBits            int // key size in bits when known, else 0
	Issuer             string
	Subject            string
	SerialNumber       string   // hex
	DNSNames           []string // subject alternative names
	Fingerprint        string   // SHA-256 of the DER/raw material, hex
	VerifyError        string   // chain/hostname/validity error when verify requested, else ""
}

// CertSamplerFunc fetches a TLS endpoint's leaf certificate. Injected for tests;
// the default dials the host and inspects the presented chain.
type CertSamplerFunc func(ctx context.Context, host, port, serverName string, verify bool) (CertSample, error)

// certOptions configures which certificate conditions raise a problem.
type certOptions struct {
	expiresInDays  int
	verify         bool
	onAlgoChange   bool
	onIssuerChange bool
	onChange       bool
	// expiryGrades are the kept `levels:` tiers, each an expiry window in days.
	expiryGrades grades[int]
}

// expiryGrades parses the kept tiers of a cert or http check; key is the
// type's expiry-window key.
func expiryGrades(specs []levelSpec, key string) grades[int] {
	return parseGrades(specs, func(tier map[string]any) (int, bool) {
		days, ok := cfgval.Int(tier[key])
		return days, ok && days > 0
	})
}

// levelGrade is the gravest tier whose window the material has entered, an
// expired certificate included.
func (o certOptions) levelGrade(daysLeft int, hasExpiry bool) severity.Level {
	return o.expiryGrades.highest(func(days int) bool { return hasExpiry && daysLeft < days })
}

// Certificate problems grade themselves when the check declares no severity:
// material that is already unusable is critical, a certificate entering its
// renewal window is an advisory to plan around, and a broken chain or an
// unexpected change is an error.
const (
	certGradeUnusable = severity.Critical
	certGradeExpiring = severity.Warning
	certGradeProblem  = severity.Error
)

// gradeCert applies a certificate result's self-grade when nothing is
// declared, then raises it by any expiry tier the material has entered. A
// declared severity always wins over the self-grade.
func gradeCert(res Result, declared severity.Level, opts certOptions, grade severity.Level, daysLeft int, hasExpiry bool) Result {
	if !declared.Valid() && res.Observation() == ObservationFailing {
		res.Severity = grade
	}
	return raiseSeverity(res, opts.levelGrade(daysLeft, hasExpiry))
}

type certOptionKeys struct {
	expiresInDays  string
	verify         string
	onAlgoChange   string
	onIssuerChange string
	onChange       string
}

var certCheckOptionKeys = certOptionKeys{
	expiresInDays:  CheckKeyExpiresInDays,
	verify:         CheckKeyCertVerify,
	onAlgoChange:   CheckKeyOnAlgorithmChange,
	onIssuerChange: CheckKeyOnIssuerChange,
	onChange:       CheckKeyOnChange,
}

var httpCertOptionKeys = certOptionKeys{
	expiresInDays:  CheckKeyCertExpiresInDays,
	verify:         CheckKeyCertVerify,
	onAlgoChange:   CheckKeyCertOnAlgorithmChange,
	onIssuerChange: CheckKeyCertOnIssuerChange,
	onChange:       CheckKeyCertOnChange,
}

func certOptionsFromEntry(entry map[string]any, keys certOptionKeys, levels []levelSpec) certOptions {
	days := 0
	if value, ok := cfgval.Int(entry[keys.expiresInDays]); ok {
		days = value
	}
	return certOptions{
		expiresInDays:  days,
		verify:         boolDefaultTrue(entry[keys.verify]),
		onAlgoChange:   cfgval.Bool(entry[keys.onAlgoChange]),
		onIssuerChange: cfgval.Bool(entry[keys.onIssuerChange]),
		onChange:       cfgval.Bool(entry[keys.onChange]),
		expiryGrades:   expiryGrades(levels, keys.expiresInDays),
	}
}

// certEvaluator turns a CertSample into the problems it represents under a set
// of certOptions. It is stateful for change detection — it remembers the
// previous sample's algorithm, issuer and fingerprint — so a change condition
// only fires from the second observation onward.
type certEvaluator struct {
	primed     bool
	lastAlgo   string
	lastIssuer string
	lastFP     string
}

// evaluate reports the problems for sample s under opts at time now, plus the
// days until expiry, whether the material has an expiry at all, and the self-
// grade of the gravest problem.
func (e *certEvaluator) evaluate(s CertSample, opts certOptions, now time.Time) (problems []string, daysLeft int, hasExpiry bool, grade severity.Level) {
	add := func(problem string, level severity.Level) {
		problems = append(problems, problem)
		grade = severity.Max(grade, level)
	}
	hasExpiry = !s.NotAfter.IsZero()
	if hasExpiry {
		daysLeft = int(s.NotAfter.Sub(now).Hours() / units.HoursPerDay)
		switch {
		case now.After(s.NotAfter):
			add("expired", certGradeUnusable)
		case now.Before(s.NotBefore):
			add("not yet valid", certGradeUnusable)
		case opts.expiresInDays > 0 && daysLeft < opts.expiresInDays:
			add(fmt.Sprintf("expires in %d days", daysLeft), certGradeExpiring)
		}
	}
	if opts.verify && s.VerifyError != "" {
		add("chain: "+s.VerifyError, certGradeProblem)
	}
	// A key carries no signature: its own algorithm is the one that can change.
	algoKind, algo := "signature", s.SignatureAlgorithm
	if algo == "" {
		algoKind, algo = "key", s.PublicKeyAlgorithm
	}
	if !e.primed {
		e.primed = true
	} else {
		if opts.onAlgoChange && algo != e.lastAlgo {
			add(algoKind+" algorithm "+e.lastAlgo+" -> "+algo, certGradeProblem)
		}
		if opts.onIssuerChange && s.Issuer != e.lastIssuer {
			add("issuer changed", certGradeProblem)
		}
		if opts.onChange && s.Fingerprint != e.lastFP {
			add("certificate changed", certGradeProblem)
		}
	}
	e.lastAlgo, e.lastIssuer, e.lastFP = algo, s.Issuer, s.Fingerprint
	return problems, daysLeft, hasExpiry, grade
}

// certCheck inspects TLS material from a live endpoint or local file. It is
// health-style: OK means the material is acceptable. Expiry, verification and
// change predicates produce alerts. Service workers and host watches reuse the
// check instance across cycles, so change detection persists until a config
// reload/worker rebuild creates a fresh baseline.
type certCheck struct {
	base
	host       string
	port       string
	serverName string
	path       string
	iface      string // egress interface of the default sampler
	certOptions
	sampler CertSamplerFunc

	eval certEvaluator
}

// source is the human-readable origin of the material (file path or host).
func (c *certCheck) source() string {
	if c.path != "" {
		return c.path
	}
	return c.host
}

func (c *certCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start

	var s CertSample
	if c.path != "" {
		// File source: a missing file is a configuration problem, so it is an
		// alert (unlike a transient network error below). One that cannot be read
		// or parsed says nothing about the certificate: unavailable.
		data, err := hostfs.ReadFileTarget(c.path)
		if err != nil {
			if os.IsNotExist(err) {
				// The material is gone: nothing the service could serve from it.
				res := c.result(false, fmt.Sprintf("%s: %v", c.path, err), start)
				return gradeCert(res, c.severity, c.certOptions, certGradeUnusable, 0, false)
			}
			return c.unavailableResult(fmt.Sprintf("%s: %v", c.path, err), start)
		}
		parsed, err := parseCertMaterial(data)
		if err != nil {
			return c.unavailableResult(fmt.Sprintf("%s: %v", c.path, err), start)
		}
		s = parsed
	} else {
		sampler := c.sampler
		if sampler == nil {
			sampler = c.dialSample
		}
		sampled, err := sampler(ctx, c.host, c.port, c.serverName, c.verify)
		if err != nil {
			// Cannot retrieve the certificate (network/TLS error): OK keeps a
			// failed: rule quiet, since reachability belongs to a tcp/http check,
			// but the cycle is still unavailable. Health, SLA and watch events
			// treat it like any probe that could not look, and neither a guard
			// nor a required preflight or verify can authorize an operation from it.
			res := c.result(true, fmt.Sprintf("cert %s:%s: %v", c.host, c.port, err), start)
			res.Unavailable = true
			return res
		}
		s = sampled
	}

	problems, daysLeft, hasExpiry, grade := c.eval.evaluate(s, c.certOptions, time.Now())

	healthy := len(problems) == 0
	src := c.source()
	msg := certMessage(src, s, daysLeft, hasExpiry)
	if !healthy {
		msg = src + ": " + strings.Join(problems, "; ")
	}
	res := gradeCert(c.result(healthy, msg, start), c.severity, c.certOptions, grade, daysLeft, hasExpiry)
	res.Data = certData(src, c.host, c.path, s, daysLeft, hasExpiry)
	if healthy && hasExpiry {
		res.Data[DataKeySummary] = fmt.Sprintf("Valid for %d days", daysLeft)
	}
	return res
}

// certMessage builds the healthy (no-alert) summary line for the material.
func certMessage(src string, s CertSample, daysLeft int, hasExpiry bool) string {
	if hasExpiry {
		return fmt.Sprintf("%s: valid %d days (until %s), %s, issuer %s", src, daysLeft, s.NotAfter.Format(time.DateOnly), s.SignatureAlgorithm, s.Issuer)
	}
	msg := fmt.Sprintf("%s: %s", src, s.Kind)
	if s.PublicKeyAlgorithm != "" {
		msg += ", " + s.PublicKeyAlgorithm
		if s.KeyBits > 0 {
			msg += fmt.Sprintf(" %d bits", s.KeyBits)
		}
	}
	return msg
}

// certData assembles the Result data map, including only fields that apply to the
// material's kind.
func certData(source, host, path string, s CertSample, daysLeft int, hasExpiry bool) map[string]any {
	data := map[string]any{
		DataKeyKind:        s.Kind,
		DataKeySource:      source,
		DataKeyFingerprint: s.Fingerprint,
	}
	if host != "" {
		data[DataKeyHost] = host
	}
	if path != "" {
		data[DataKeyPath] = path
	}
	if s.SignatureAlgorithm != "" {
		data[DataKeySignatureAlgorithm] = s.SignatureAlgorithm
	}
	if s.PublicKeyAlgorithm != "" {
		data[DataKeyPublicKeyAlgorithm] = s.PublicKeyAlgorithm
	}
	if s.KeyBits > 0 {
		data[DataKeyKeyBits] = s.KeyBits
	}
	if s.Subject != "" {
		data[DataKeySubject] = s.Subject
	}
	if s.Issuer != "" {
		data[DataKeyIssuer] = s.Issuer
	}
	if s.SerialNumber != "" {
		data[DataKeySerialNumber] = s.SerialNumber
	}
	if len(s.DNSNames) > 0 {
		data[DataKeyDNSNames] = s.DNSNames
	}
	if hasExpiry {
		data[DataKeyDaysLeft] = daysLeft
		data[DataKeyValue] = daysLeft
		data[DataKeyNotBefore] = s.NotBefore.Format(time.RFC3339)
		data[DataKeyNotAfter] = s.NotAfter.Format(time.RFC3339)
	}
	return data
}

// parseCertMaterial inspects a file's bytes and recognises the common TLS/SSH
// material formats: PEM certificate, certificate request (CSR), PKCS#1/EC/PKCS#8
// private keys, PKIX public key, OpenSSH private key, and OpenSSH public key
// (authorized_keys line). Unknown PEM blocks (e.g. DH PARAMETERS) are reported by
// kind with a fingerprint. A PEM bundle uses its first certificate, even when
// a key precedes it; without a certificate it uses the first block. It returns
// an error when nothing is recognised.
func parseCertMaterial(data []byte) (CertSample, error) {
	block := certMaterialPEMBlock(data)
	if block == nil {
		// Not PEM — try an OpenSSH authorized_keys public key line.
		if pub, _, _, _, err := ssh.ParseAuthorizedKey(data); err == nil {
			return CertSample{
				Kind:               certKindOpenSSHPublicKey,
				PublicKeyAlgorithm: pub.Type(),
				Fingerprint:        ssh.FingerprintSHA256(pub),
			}, nil
		}
		return CertSample{}, errors.New("unrecognized certificate/key material")
	}

	sum := sha256.Sum256(block.Bytes)
	fp := hex.EncodeToString(sum[:])

	switch block.Type {
	case certPEMTypeCertificate:
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return CertSample{}, fmt.Errorf("parse X.509 certificate: %w", err)
		}
		return certSampleFromCert(cert), nil
	case certPEMTypeCertificateRequest, certPEMTypeNewCertificateRequest:
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil {
			return CertSample{}, fmt.Errorf("parse X.509 certificate request: %w", err)
		}
		algo, bits := keyAlgoBits(csr.PublicKey)
		return CertSample{
			Kind:               certKindCertificateRequest,
			SignatureAlgorithm: csr.SignatureAlgorithm.String(),
			PublicKeyAlgorithm: algo,
			KeyBits:            bits,
			Subject:            csr.Subject.String(),
			DNSNames:           csr.DNSNames,
			Fingerprint:        fp,
		}, nil
	case certPEMTypeRSAPrivateKey:
		key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return CertSample{}, fmt.Errorf("parse PKCS#1 private key: %w", err)
		}
		return privateKeySample(certKindPrivateKey, key, fp), nil
	case certPEMTypeECPrivateKey:
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return CertSample{}, fmt.Errorf("parse EC private key: %w", err)
		}
		return privateKeySample(certKindPrivateKey, key, fp), nil
	case certPEMTypePrivateKey:
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return CertSample{}, fmt.Errorf("parse PKCS#8 private key: %w", err)
		}
		return privateKeySample(certKindPrivateKey, key, fp), nil
	case certPEMTypePublicKey:
		key, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return CertSample{}, fmt.Errorf("parse PKIX public key: %w", err)
		}
		algo, bits := keyAlgoBits(key)
		return CertSample{
			Kind:               certKindPublicKey,
			PublicKeyAlgorithm: algo,
			KeyBits:            bits,
			Fingerprint:        fp,
		}, nil
	case certPEMTypeOpenSSHPrivateKey:
		key, err := ssh.ParseRawPrivateKey(data)
		if err != nil {
			return CertSample{}, fmt.Errorf("parse OpenSSH private key: %w", err)
		}
		return privateKeySample(certKindOpenSSHPrivateKey, key, fp), nil
	default:
		// Unknown PEM block (e.g. DH PARAMETERS): report what we can.
		return CertSample{
			Kind:        strings.ToLower(strings.ReplaceAll(block.Type, " ", "_")),
			Fingerprint: fp,
		}, nil
	}
}

// certMaterialPEMBlock keeps certificate validity visible in combined key/cert
// files while preserving standalone key, request and parameter inspection.
func certMaterialPEMBlock(data []byte) *pem.Block {
	first, rest := pem.Decode(data)
	for block := first; block != nil; block, rest = pem.Decode(rest) {
		if block.Type == certPEMTypeCertificate {
			return block
		}
		// openssl ecparam -genkey writes the curve before the key it belongs to.
		if strings.HasSuffix(first.Type, " PARAMETERS") {
			first = block
		}
	}
	return first
}

// privateKeySample builds a CertSample for a parsed private key of the given kind.
func privateKeySample(kind string, key any, fp string) CertSample {
	algo, bits := keyAlgoBits(key)
	return CertSample{
		Kind:               kind,
		PublicKeyAlgorithm: algo,
		KeyBits:            bits,
		Fingerprint:        fp,
	}
}

// keyAlgoBits reports the public-key algorithm name and key size in bits for a
// parsed public or private key. Unknown key types yield ("", 0).
func keyAlgoBits(key any) (string, int) {
	switch k := key.(type) {
	case *rsa.PrivateKey:
		return keyAlgorithmRSA, k.N.BitLen()
	case *rsa.PublicKey:
		return keyAlgorithmRSA, k.N.BitLen()
	case *ecdsa.PrivateKey:
		return keyAlgorithmECDSA, k.Curve.Params().BitSize
	case *ecdsa.PublicKey:
		return keyAlgorithmECDSA, k.Curve.Params().BitSize
	case ed25519.PrivateKey, *ed25519.PrivateKey, ed25519.PublicKey, *ed25519.PublicKey:
		return keyAlgorithmEd25519, ed25519KeyBits
	default:
		return "", 0
	}
}

// certSampleFromCert populates a CertSample from a parsed x509 certificate.
func certSampleFromCert(leaf *x509.Certificate) CertSample {
	sum := sha256.Sum256(leaf.Raw)
	_, bits := keyAlgoBits(leaf.PublicKey)
	return CertSample{
		Kind:               certKindCertificate,
		NotBefore:          leaf.NotBefore,
		NotAfter:           leaf.NotAfter,
		SignatureAlgorithm: leaf.SignatureAlgorithm.String(),
		PublicKeyAlgorithm: leaf.PublicKeyAlgorithm.String(),
		KeyBits:            bits,
		Issuer:             leaf.Issuer.String(),
		Subject:            leaf.Subject.String(),
		SerialNumber:       leaf.SerialNumber.Text(certSerialNumberBase),
		DNSNames:           leaf.DNSNames,
		Fingerprint:        hex.EncodeToString(sum[:]),
	}
}

// verifyCertChain validates leaf against the system roots, using peers as the
// candidate intermediates, and checks it covers serverName. It returns the
// verification error string, or "" when the certificate is valid.
func verifyCertChain(leaf *x509.Certificate, peers []*x509.Certificate, serverName string) string {
	inter := x509.NewCertPool()
	for _, c := range peers {
		inter.AddCert(c)
	}
	// Nil Roots is the system pool, loaded once; SystemCertPool would copy it
	// on every verification.
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: serverName, Intermediates: inter}); err != nil {
		return err.Error()
	}
	return ""
}

const certVerificationPendingLimit = 16

type certChainVerifier func(*x509.Certificate, []*x509.Certificate, string) string

type certVerificationResult struct {
	chain   [sha256.Size]byte
	verdict string
}

// certVerification transfers observe-only chain verdicts from the TLS
// handshake to the check that reports them. A small bounded queue handles
// concurrent handshakes without retaining verdicts indefinitely when a
// completed handshake does not yield a response to the caller.
type certVerification struct {
	enabled    bool
	serverName string
	verify     certChainVerifier

	mu      sync.Mutex
	pending []certVerificationResult
}

func newCertVerification(enabled bool, serverName string) *certVerification {
	return &certVerification{enabled: enabled, serverName: serverName, verify: verifyCertChain}
}

func (v *certVerification) observe(cs tls.ConnectionState) error {
	if !v.enabled || len(cs.PeerCertificates) == 0 {
		return nil
	}
	// HTTP connections to IP literals omit SNI. Defer verification until the
	// response supplies the request hostname rather than verifying without it.
	name := v.verificationName(cs)
	if name == "" {
		return nil
	}
	verdict := v.verify(cs.PeerCertificates[0], cs.PeerCertificates[1:], name)
	result := certVerificationResult{chain: certVerificationChain(cs, name), verdict: verdict}

	v.mu.Lock()
	if len(v.pending) == certVerificationPendingLimit {
		copy(v.pending, v.pending[1:])
		v.pending = v.pending[:len(v.pending)-1]
	}
	v.pending = append(v.pending, result)
	v.mu.Unlock()
	return nil
}

func (v *certVerification) consume(cs tls.ConnectionState) string {
	if !v.enabled || len(cs.PeerCertificates) == 0 {
		return ""
	}
	name := v.verificationName(cs)
	chain := certVerificationChain(cs, name)
	v.mu.Lock()
	for i, result := range v.pending {
		if result.chain != chain {
			continue
		}
		copy(v.pending[i:], v.pending[i+1:])
		v.pending[len(v.pending)-1] = certVerificationResult{}
		v.pending = v.pending[:len(v.pending)-1]
		v.mu.Unlock()
		return result.verdict
	}
	v.mu.Unlock()

	// A reused HTTP connection has no new handshake callback. Verify once here
	// so every reported sample still carries a current chain verdict.
	return v.verify(cs.PeerCertificates[0], cs.PeerCertificates[1:], name)
}

func (v *certVerification) verificationName(cs tls.ConnectionState) string {
	if v.serverName != "" {
		return v.serverName
	}
	return cs.ServerName
}

func certVerificationChain(cs tls.ConnectionState, serverName string) [sha256.Size]byte {
	hash := sha256.New()
	_, _ = hash.Write([]byte(serverName))
	for _, cert := range cs.PeerCertificates {
		if cert == nil {
			continue
		}
		sum := sha256.Sum256(cert.Raw)
		_, _ = hash.Write(sum[:])
	}
	var chain [sha256.Size]byte
	copy(chain[:], hash.Sum(nil))
	return chain
}

// inspectionTLSConfig is the TLS config every certificate probe dials with.
// Transport-level verification is disabled on purpose: reporting WHY a
// certificate fails is the probe's whole job, and an aborted handshake would
// reduce every expired or mis-issued chain to an opaque dial error. The
// verification itself is not skipped — VerifyConnection runs the real chain
// verification when requested and records its verdict for the caller. The
// verdict never aborts the connection because reporting invalid chains is the
// check's job. minVersion 0 keeps the library default.
func inspectionTLSConfig(serverName string, minVersion uint16, verification *certVerification) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // G402: deliberate — see the function comment; VerifyConnection below runs the real verification without aborting.
		ServerName:         serverName,
		MinVersion:         minVersion,
		VerifyConnection:   verification.observe,
	}
}

// dialSample dials host:port over TLS (without failing on an invalid
// certificate, so it can be inspected) and reads the leaf certificate, optionally
// verifying the chain and hostname against the system roots.
func (c *certCheck) dialSample(ctx context.Context, host, port, serverName string, verify bool) (CertSample, error) {
	verification := newCertVerification(verify, serverName)
	cfg := inspectionTLSConfig(serverName, 0, verification)
	nc, err := (&tls.Dialer{NetDialer: conn.BindDialer(c.iface), Config: cfg}).DialContext(ctx, conn.TransportTCP, net.JoinHostPort(host, port))
	if err != nil {
		return CertSample{}, fmt.Errorf("dial TLS endpoint %s: %w", net.JoinHostPort(host, port), err)
	}
	defer func() { _ = nc.Close() }()
	tlsConn, ok := nc.(*tls.Conn)
	if !ok {
		return CertSample{}, fmt.Errorf("TLS dialer returned %T, want *tls.Conn", nc)
	}
	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return CertSample{}, errors.New("no certificate presented")
	}
	leaf := state.PeerCertificates[0]

	s := certSampleFromCert(leaf)
	s.VerifyError = verification.consume(state)
	return s, nil
}
