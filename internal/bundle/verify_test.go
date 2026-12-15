package bundle

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"math/big"
	"strings"
	"testing"
	"time"
)

var (
	oidSHA1   = asn1.ObjectIdentifier{1, 3, 14, 3, 2, 26}
	oidSHA256 = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}
)

// signingCert returns a self-signed certificate with a bits-bit RSA key,
// valid for an hour either side of now, after mutate edits its template.
func signingCert(t *testing.T, bits int, mutate func(*x509.Certificate)) (*x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{Organization: []string{"unit test only"}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	if mutate != nil {
		mutate(template)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// cmsSigning describes a detached CMS SignedData as RAUC makes it; tests
// change one part to tamper with it.
type cmsSigning struct {
	payload []byte
	sid     *x509.Certificate // the signer identity (issuer and serial)
	key     *rsa.PrivateKey   // the signing key
	certs   [][]byte          // embedded certificates
	digest  asn1.ObjectIdentifier
	hash    crypto.Hash
	sigAlg  asn1.ObjectIdentifier
	attrs   [][]byte // signed attributes; nil gives contentType and messageDigest
	noAttrs bool
	keyID   bool // identify the signer by subject key identifier (version 3)
	// digestParams and sigParams replace the algorithms' parameters
	// (absent and NULL).
	digestParams, sigParams []byte
	// digestSet replaces the SignedData's digest algorithms (by default
	// the signer's).
	digestSet []byte
	afterSig  func(attrs, signature []byte) ([]byte, []byte)
}

func attribute(t *testing.T, oid asn1.ObjectIdentifier, values ...[]byte) []byte {
	t.Helper()
	return derContainer(t, 0, asn1.TagSequence, der(t, oid), derContainer(t, 0, asn1.TagSet, values...))
}

// squashfsPayload is a payload whose SquashFS superblock says it uses used
// bytes.
func squashfsPayload(size int, used uint64) []byte {
	payload := make([]byte, size)
	copy(payload, "hsqs")
	if size >= 96 {
		binary.LittleEndian.PutUint16(payload[28:30], 4)
		binary.LittleEndian.PutUint64(payload[40:48], used)
	}
	if size > 96 {
		copy(payload[96:], "synthetic payload, never executed")
	}
	return payload
}

func (s cmsSigning) bundle(t *testing.T) []byte {
	t.Helper()
	if s.digest == nil {
		s.digest, s.hash = oidSHA256, crypto.SHA256
	}
	if s.sigAlg == nil {
		s.sigAlg = oidRSAEncryption
	}
	h := s.hash.New()
	h.Write(s.payload)
	attrs := s.attrs
	if attrs == nil {
		attrs = [][]byte{attribute(t, oidContentType, der(t, oidData)), attribute(t, oidMessageDigest, der(t, h.Sum(nil)))}
	}
	set := derContainer(t, 0, asn1.TagSet, attrs...)
	signed := set
	if s.noAttrs {
		signed = s.payload
	}
	h = s.hash.New()
	h.Write(signed)
	signature, err := rsa.SignPKCS1v15(rand.Reader, s.key, s.hash, h.Sum(nil))
	if err != nil {
		t.Fatal(err)
	}
	implicit := append([]byte{0xa0}, set[1:]...)
	if s.afterSig != nil {
		implicit, signature = s.afterSig(implicit, signature)
	}
	version, sid := 1, derContainer(t, 0, asn1.TagSequence, s.sid.RawIssuer, der(t, s.sid.SerialNumber))
	if s.keyID {
		version, sid = 3, der(t, asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, Bytes: s.sid.SubjectKeyId})
	}
	sigParams := []byte{5, 0}
	if s.sigParams != nil {
		sigParams = s.sigParams
	}
	fields := [][]byte{der(t, version), sid, derContainer(t, 0, asn1.TagSequence, der(t, s.digest), s.digestParams)}
	if !s.noAttrs {
		fields = append(fields, implicit)
	}
	fields = append(fields, derContainer(t, 0, asn1.TagSequence, der(t, s.sigAlg), sigParams), der(t, signature))
	digests := s.digestSet
	if digests == nil {
		digests = derContainer(t, 0, asn1.TagSequence, der(t, s.digest), s.digestParams)
	}
	cms := signedDataFixture(t, cmsFixture{certificates: s.certs, digests: digests, signers: [][]byte{derContainer(t, 0, asn1.TagSequence, fields...)}})
	bundle := append(append([]byte{}, s.payload...), cms...)
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(cms)))
	return append(bundle, length[:]...)
}

func TestVerifyBundleAcceptsTheTrustedSigner(t *testing.T) {
	cert, key := signingCert(t, 2048, nil)
	good := cmsSigning{payload: squashfsPayload(8192, 8000), sid: cert, key: key, certs: [][]byte{cert.Raw}}
	path := writeTestFile(t, t.TempDir(), "good.raucb", good.bundle(t))
	if err := verifyAs(path, cert); err != nil {
		t.Fatal(err)
	}
	// As for OpenSSL, the CMS must carry the signer's certificate.
	good.certs = nil
	if err := verifyAs(writeTestFile(t, t.TempDir(), "no-cert.raucb", good.bundle(t)), cert); err == nil {
		t.Fatal("CMS without certificates accepted")
	}
	good.certs = [][]byte{cert.Raw}
	// SHA-384 and SHA-512, with the signature algorithm naming its digest,
	// and SHA-256 with explicitly NULL digest parameters.
	for name, alt := range map[string]cmsSigning{
		"sha384": {digest: asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 2}, hash: crypto.SHA384, sigAlg: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 12}},
		"sha512": {digest: asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 3}, hash: crypto.SHA512, sigAlg: asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 13}},
		"null":   {digestParams: []byte{5, 0}},
	} {
		s := good
		s.digest, s.hash, s.sigAlg, s.digestParams = alt.digest, alt.hash, alt.sigAlg, alt.digestParams
		if err := verifyAs(writeTestFile(t, t.TempDir(), name+".raucb", s.bundle(t)), cert); err != nil {
			t.Fatal(name, err)
		}
	}
	// A signer identified by subject key identifier.
	skid, skidKey := signingCert(t, 2048, func(c *x509.Certificate) { c.SubjectKeyId = []byte{1, 2, 3, 4, 5, 6, 7, 8} })
	byKeyID := cmsSigning{payload: squashfsPayload(8192, 8000), sid: skid, key: skidKey, certs: [][]byte{skid.Raw}, keyID: true}
	if err := verifyAs(writeTestFile(t, t.TempDir(), "skid.raucb", byKeyID.bundle(t)), skid); err != nil {
		t.Fatal("subject key identifier signer", err)
	}
	if err := verifyAs(writeTestFile(t, t.TempDir(), "skid.raucb", byKeyID.bundle(t)), cert); err == nil ||
		!strings.Contains(err.Error(), "not signed by a certificate that ogvm trusts") {
		t.Fatal("subject key identifier of another certificate accepted", err)
	}
}

func TestVerifyBundleRejectsTampering(t *testing.T) {
	cert, key := signingCert(t, 2048, nil)
	other, otherKey := signingCert(t, 2048, nil) // same issuer and serial, another key
	payload := squashfsPayload(8192, 8000)
	sum := sha256.Sum256(payload)
	contentType := attribute(t, oidContentType, der(t, oidData))
	digest := attribute(t, oidMessageDigest, der(t, sum[:]))
	base := cmsSigning{payload: payload, sid: cert, key: key, certs: [][]byte{cert.Raw}}
	flip := func(data []byte, offset int) []byte {
		data = append([]byte{}, data...)
		data[offset] ^= 1
		return data
	}
	for _, tc := range []struct {
		name, want string
		bundle     func() []byte
		anchor     *x509.Certificate
	}{
		{"payload byte", "does not match its signed digest", func() []byte { return flip(base.bundle(t), 4000) }, cert},
		{"superblock byte", "does not match its signed digest", func() []byte { return flip(base.bundle(t), 50) }, cert},
		{"signature byte", "signature does not verify", func() []byte {
			s := base
			s.afterSig = func(a, sig []byte) ([]byte, []byte) { return a, flip(sig, 10) }
			return s.bundle(t)
		}, cert},
		{"signed attribute byte", "signature does not verify", func() []byte {
			s := base
			s.afterSig = func(a, sig []byte) ([]byte, []byte) { return flip(a, len(a)-1), sig }
			return s.bundle(t)
		}, cert},
		{"another key, trusted identity", "signature does not verify", func() []byte {
			s := base
			s.key = otherKey
			return s.bundle(t)
		}, cert},
		{"another key, its own certificate embedded", "not signed by a certificate that ogvm trusts", func() []byte {
			s := base
			s.key, s.certs = otherKey, [][]byte{other.Raw}
			return s.bundle(t)
		}, cert},
		{"signer certificate not embedded", "not signed by a certificate that ogvm trusts", func() []byte {
			s := base
			unrelated, _ := signingCert(t, 2048, func(c *x509.Certificate) { c.SerialNumber = big.NewInt(9) })
			s.certs = [][]byte{unrelated.Raw}
			return s.bundle(t)
		}, cert},
		{"signer digest not declared", "not among the SignedData's digest algorithms", func() []byte {
			s := base
			s.digestSet = derContainer(t, 0, asn1.TagSequence, der(t, asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 3}))
			return s.bundle(t)
		}, cert},
		{"signer digest declared with parameters", "not among the SignedData's digest algorithms", func() []byte {
			s := base
			s.digestSet = derContainer(t, 0, asn1.TagSequence, der(t, oidSHA256), der(t, 1))
			return s.bundle(t)
		}, cert},
		{"an unknown digest declared too", "unsupported CMS digest algorithm", func() []byte {
			s := base
			s.digestSet = append(derContainer(t, 0, asn1.TagSequence, der(t, oidSHA256), []byte{5, 0}),
				derContainer(t, 0, asn1.TagSequence, der(t, asn1.ObjectIdentifier{1, 2, 3, 4}), []byte{5, 0})...)
			return s.bundle(t)
		}, cert},
		{"signed by another certificate", "not the sole signer", func() []byte {
			s := base
			s.sid = &x509.Certificate{RawIssuer: other.RawIssuer, SerialNumber: big.NewInt(2)}
			return s.bundle(t)
		}, cert},
		{"no signed attributes", "no signed attributes", func() []byte {
			s := base
			s.noAttrs = true
			return s.bundle(t)
		}, cert},
		{"two messageDigests", "more than once", func() []byte {
			s := base
			s.attrs = [][]byte{contentType, digest, digest}
			return s.bundle(t)
		}, cert},
		{"no messageDigest", "no single messageDigest", func() []byte {
			s := base
			s.attrs = [][]byte{contentType}
			return s.bundle(t)
		}, cert},
		{"two messageDigest values", "no single messageDigest", func() []byte {
			s := base
			s.attrs = [][]byte{contentType, attribute(t, oidMessageDigest, der(t, sum[:]), der(t, sum[:]))}
			return s.bundle(t)
		}, cert},
		{"contentType not data", "contentType is not data", func() []byte {
			s := base
			s.attrs = [][]byte{attribute(t, oidContentType, der(t, oidSignedData)), digest}
			return s.bundle(t)
		}, cert},
		{"no contentType", "contentType is not data", func() []byte {
			s := base
			s.attrs = [][]byte{digest}
			return s.bundle(t)
		}, cert},
		{"messageDigest of the wrong length", "no single messageDigest", func() []byte {
			s := base
			s.attrs = [][]byte{contentType, attribute(t, oidMessageDigest, der(t, sum[:31]))}
			return s.bundle(t)
		}, cert},
		{"digest parameters", "unsupported CMS digest", func() []byte {
			s := base
			s.digestParams = der(t, []byte{1})
			return s.bundle(t)
		}, cert},
		{"signature parameters", "unsupported CMS digest", func() []byte {
			s := base
			s.sigParams = der(t, 0)
			return s.bundle(t)
		}, cert},
		{"payload under 96 bytes", "too small for a SquashFS image", func() []byte {
			s := base
			s.payload = squashfsPayload(95, 95)
			return s.bundle(t)
		}, cert},
		{"SHA-1", "unsupported CMS digest", func() []byte {
			s := base
			s.digest, s.hash = oidSHA1, crypto.SHA1
			return s.bundle(t)
		}, cert},
		{"digest and signature algorithm disagree", "unsupported CMS digest", func() []byte {
			s := base
			s.sigAlg = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 13}
			return s.bundle(t)
		}, cert},
		{"SquashFS beyond the payload", "beyond the signed payload", func() []byte {
			s := base
			s.payload = squashfsPayload(8192, 8193)
			return s.bundle(t)
		}, cert},
		{"SquashFS 3", "not a SquashFS 4 image", func() []byte {
			s := base
			s.payload = squashfsPayload(8192, 8000)
			binary.LittleEndian.PutUint16(s.payload[28:30], 3)
			return s.bundle(t)
		}, cert},
		{"not SquashFS", "plain SquashFS", func() []byte { return append([]byte("xxxx"), base.bundle(t)[4:]...) }, cert},
		{"trusted certificate is another", "not signed by a certificate that ogvm trusts", func() []byte { return base.bundle(t) },
			&x509.Certificate{RawIssuer: []byte{0x30, 0}, RawSubject: []byte{0x30, 0}, SerialNumber: big.NewInt(1),
				NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestFile(t, t.TempDir(), "bundle.raucb", tc.bundle())
			err := verifyAs(path, tc.anchor)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestVerifyBundleTrailerBounds(t *testing.T) {
	cert, key := signingCert(t, 2048, nil)
	good := cmsSigning{payload: squashfsPayload(8192, 8000), sid: cert, key: key, certs: [][]byte{cert.Raw}}.bundle(t)
	withLength := func(n uint64) []byte {
		b := append([]byte{}, good...)
		binary.BigEndian.PutUint64(b[len(b)-8:], n)
		return b
	}
	// RAUC's limit is 64 KiB of signature.
	padded := append(append(squashfsPayload(8192, 8000), make([]byte, 64*1024+1)...), make([]byte, 8)...)
	binary.BigEndian.PutUint64(padded[len(padded)-8:], 64*1024+1)
	for name, data := range map[string][]byte{
		"zero length":      withLength(0),
		"beyond the file":  withLength(uint64(len(good))),
		"over 64 KiB":      padded,
		"truncated":        good[:len(good)-1],
		"wrong CMS length": withLength(uint64(len(good) - 8 - 9000)),
	} {
		t.Run(name, func(t *testing.T) {
			if err := verifyAs(writeTestFile(t, t.TempDir(), "b.raucb", data), cert); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// The trust anchor must pass what OpenSSL checks of it: validity now and the
// S/MIME signing purpose, and it must be self-issued.
func TestVerifyBundleChecksTheTrustAnchor(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		bits       int
		mutate     func(*x509.Certificate)
	}{
		{"expired", "not valid now", 2048, func(c *x509.Certificate) {
			c.NotBefore, c.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
		}},
		{"not yet valid", "not valid now", 2048, func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Hour) }},
		{"key usage without signing", "key usage", 2048, func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageKeyEncipherment }},
		{"extended key usage without S/MIME", "extended key usage", 2048, func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} }},
		{"any extended key usage", "extended key usage", 2048, func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageAny} }},
		{"Netscape server only", "Netscape type", 2048, func(c *x509.Certificate) {
			c.ExtraExtensions = []pkix.Extension{{Id: oidNetscapeType, Value: mustMarshal(asn1.BitString{Bytes: []byte{0x40}, BitLength: 2})}}
		}},
		{"empty extended key usage", "extended key usage", 2048, func(c *x509.Certificate) {
			c.ExtraExtensions = []pkix.Extension{{Id: oidExtKeyUsage, Value: []byte{0x30, 0}}}
		}},
		{"unknown critical extension", "unsupported critical extension", 2048, func(c *x509.Certificate) {
			c.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 99999, 1}, Critical: true, Value: []byte{5, 0}}}
		}},
		{"good: critical Netscape type", "", 2048, func(c *x509.Certificate) {
			c.ExtraExtensions = []pkix.Extension{{Id: oidNetscapeType, Critical: true, Value: mustMarshal(asn1.BitString{Bytes: []byte{0x20}, BitLength: 3})}}
		}},
		{"1024-bit key", "at least 2048 bits", 1024, nil},
		{"good: S/MIME usages", "", 2048, func(c *x509.Certificate) {
			c.KeyUsage, c.ExtKeyUsage = x509.KeyUsageContentCommitment, []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection}
			c.ExtraExtensions = []pkix.Extension{{Id: oidNetscapeType, Value: mustMarshal(asn1.BitString{Bytes: []byte{0x20}, BitLength: 3})}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cert, key := signingCert(t, tc.bits, tc.mutate)
			bundle := cmsSigning{payload: squashfsPayload(8192, 8000), sid: cert, key: key, certs: [][]byte{cert.Raw}}.bundle(t)
			err := verifyAs(writeTestFile(t, t.TempDir(), "b.raucb", bundle), cert)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
	// An anchor that is not self-issued (as OpenSSL needs without partial
	// chains), signed by a CA key.
	ca, caKey := signingCert(t, 2048, func(c *x509.Certificate) { c.IsCA, c.BasicConstraintsValid, c.Subject.CommonName = true, true, "CA" })
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	template := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	bundle := cmsSigning{payload: squashfsPayload(8192, 8000), sid: leaf, key: key, certs: [][]byte{leaf.Raw}}.bundle(t)
	if err := verifyAs(writeTestFile(t, t.TempDir(), "b.raucb", bundle), leaf); err == nil || !strings.Contains(err.Error(), "self-issued") {
		t.Fatal(err)
	}
	// Signed by the leaf of a trusted CA: RAUC would accept it with the CA
	// as keyring; ogvm trusts only the pinned signer itself.
	if err := verifyAs(writeTestFile(t, t.TempDir(), "b.raucb", bundle), ca); err == nil || !strings.Contains(err.Error(), "not signed by a certificate that ogvm trusts") {
		t.Fatal(err)
	}
}

// verifyAs verifies the bundle at path trusting only cert.
func verifyAs(path string, cert *x509.Certificate) error {
	_, err := verify(path, []string{CertPin(cert)}, time.Now())
	return err
}
