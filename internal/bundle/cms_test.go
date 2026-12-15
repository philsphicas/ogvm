package bundle

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func der(t *testing.T, value any) []byte {
	t.Helper()
	b, err := asn1.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func derContainer(t *testing.T, class, tag int, parts ...[]byte) []byte {
	t.Helper()
	return der(t, asn1.RawValue{Class: class, Tag: tag, IsCompound: true, Bytes: bytes.Join(parts, nil)})
}

type cmsFixture struct {
	certificates [][]byte
	signers      [][]byte
	digests      []byte
	payload      []byte
	extra        []byte
}

func signerFixture(t *testing.T, cert *x509.Certificate, keyID bool) []byte {
	t.Helper()
	version := 1
	sid := derContainer(t, 0, asn1.TagSequence, cert.RawIssuer, der(t, cert.SerialNumber))
	if keyID {
		version = 3
		sid = der(t, asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, Bytes: cert.SubjectKeyId})
	}
	algorithm := derContainer(t, 0, asn1.TagSequence, der(t, asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 11}), []byte{5, 0})
	return derContainer(t, 0, asn1.TagSequence,
		der(t, version), sid, algorithm, algorithm, der(t, make([]byte, 256)))
}

func signedDataFixture(t *testing.T, fixture cmsFixture) []byte {
	t.Helper()
	digests := fixture.digests
	if digests == nil {
		algorithm := derContainer(t, 0, asn1.TagSequence, der(t, asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}))
		digests = algorithm
	}
	payload := fixture.payload
	if payload == nil {
		payload = der(t, oidData)
	}
	fields := [][]byte{
		der(t, 1), derContainer(t, 0, asn1.TagSet, digests),
		derContainer(t, 0, asn1.TagSequence, payload),
	}
	if fixture.certificates != nil {
		fields = append(fields, derContainer(t, asn1.ClassContextSpecific, 0, fixture.certificates...))
	}
	fields = append(fields, derContainer(t, 0, asn1.TagSet, fixture.signers...), fixture.extra)
	signed := derContainer(t, 0, asn1.TagSequence, fields...)
	return derContainer(t, 0, asn1.TagSequence, der(t, oidSignedData),
		derContainer(t, asn1.ClassContextSpecific, 0, signed))
}

func syntheticBundle(cms []byte) []byte {
	bundle := append([]byte("hsqs synthetic payload, never executed"), cms...)
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(cms)))
	return append(bundle, length[:]...)
}

func writeTestFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testCert(t *testing.T) ([]byte, *x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "unit test only"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), cert, key
}

func TestPinnedSignerUsesThePinnedDER(t *testing.T) {
	data, cert, _ := testCert(t)
	cms := signedDataFixture(t, cmsFixture{
		certificates: [][]byte{cert.Raw}, signers: [][]byte{signerFixture(t, cert, false)},
	})
	parsed, err := pinnedSigner(cms, []string{"00", CertPin(cert)})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(parsed.Raw, cert.Raw) || !bytes.Equal(EncodeCertificate(parsed), data) {
		t.Fatal("DER or canonical PEM changed")
	}
	if _, err := pinnedSigner(cms, TrustedSigners); err == nil {
		t.Fatal("an arbitrary self-signed certificate was accepted by the built-in pins")
	}
	if _, err := pinnedSigner(cms, nil); err == nil {
		t.Fatal("accepted without pins")
	}
}

func TestPinnedCMSCertificateRejectsMalformedOrAmbiguousSigners(t *testing.T) {
	_, cert, _ := testCert(t)
	_, other, _ := testCert(t)
	signer := signerFixture(t, cert, false)
	fixtures := []struct {
		name string
		cms  []byte
	}{
		{"missing certificates", signedDataFixture(t, cmsFixture{signers: [][]byte{signer}})},
		{"empty certificates", signedDataFixture(t, cmsFixture{certificates: [][]byte{}, signers: [][]byte{signer}})},
		{"no signer", signedDataFixture(t, cmsFixture{certificates: [][]byte{cert.Raw}})},
		{"multiple signers", signedDataFixture(t, cmsFixture{certificates: [][]byte{cert.Raw}, signers: [][]byte{signer, signer}})},
		{"duplicate matching cert", signedDataFixture(t, cmsFixture{certificates: [][]byte{cert.Raw, cert.Raw}, signers: [][]byte{signer}})},
		{"ambiguous issuer serial", signedDataFixture(t, cmsFixture{certificates: [][]byte{cert.Raw, other.Raw}, signers: [][]byte{signer}})},
		{"different signer", signedDataFixture(t, cmsFixture{certificates: [][]byte{cert.Raw}, signers: [][]byte{signerFixture(t, &x509.Certificate{RawIssuer: []byte{0x30, 0}, SerialNumber: cert.SerialNumber}, false)}})},
		{"certificate not sequence", signedDataFixture(t, cmsFixture{certificates: [][]byte{der(t, []byte("not X509"))}, signers: [][]byte{signer}})},
		{"invalid X509", signedDataFixture(t, cmsFixture{certificates: [][]byte{{0x30, 0}}, signers: [][]byte{signer}})},
		{"trailing field", signedDataFixture(t, cmsFixture{certificates: [][]byte{cert.Raw}, signers: [][]byte{signer}, extra: []byte{5, 0}})},
		{"empty digest set", signedDataFixture(t, cmsFixture{certificates: [][]byte{cert.Raw}, signers: [][]byte{signer}, digests: []byte{}})},
		{"attached CMS", signedDataFixture(t, cmsFixture{certificates: [][]byte{cert.Raw}, signers: [][]byte{signer}, payload: append(der(t, oidData), derContainer(t, 2, 0, der(t, []byte("content")))...)})},
	}
	good := signedDataFixture(t, cmsFixture{certificates: [][]byte{cert.Raw}, signers: [][]byte{signer}})
	fixtures = append(fixtures,
		struct {
			name string
			cms  []byte
		}{"outer trailing DER", append(append([]byte{}, good...), 0)},
		struct {
			name string
			cms  []byte
		}{"truncated DER", good[:len(good)-1]},
		struct {
			name string
			cms  []byte
		}{"indefinite DER", []byte{0x30, 0x80, 0, 0}},
		struct {
			name string
			cms  []byte
		}{"oversized CMS", make([]byte, maxCMSBytes+1)},
	)
	many := make([][]byte, maxCMSCertificates+1)
	for i := range many {
		many[i] = cert.Raw
	}
	fixtures = append(fixtures, struct {
		name string
		cms  []byte
	}{"too many certs", signedDataFixture(t, cmsFixture{certificates: many, signers: [][]byte{signer}})})
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			if _, err := pinnedSigner(fixture.cms, []string{CertPin(cert)}); err == nil {
				t.Fatal("invalid CMS accepted")
			}
		})
	}
}

func TestPinnedCMSMatchesSubjectKeyIdentifierAndRejectsUnmatchedPinnedCert(t *testing.T) {
	_, original, key := testCert(t)
	template := *original
	template.SubjectKeyId = []byte{1, 2, 3, 4}
	raw, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	cms := signedDataFixture(t, cmsFixture{certificates: [][]byte{raw}, signers: [][]byte{signerFixture(t, cert, true)}})
	if _, err := pinnedSigner(cms, []string{CertPin(cert)}); err != nil {
		t.Fatal(err)
	}
	cert.SubjectKeyId = []byte{5, 6, 7, 8} // Changes only the test SignerIdentifier, not the embedded certificate.
	cms = signedDataFixture(t, cmsFixture{certificates: [][]byte{raw}, signers: [][]byte{signerFixture(t, cert, true)}})
	if _, err := pinnedSigner(cms, []string{CertPin(cert)}); err == nil {
		t.Fatal("pinned non-signer certificate accepted")
	}
}

type cmsOnlyReader struct {
	size  int64
	cms   []byte
	reads int
}

func (r *cmsOnlyReader) ReadAt(p []byte, offset int64) (int, error) {
	r.reads++
	switch {
	case offset == 0 && len(p) == 4:
		return copy(p, "hsqs"), nil
	case offset == r.size-8 && len(p) == 8:
		binary.BigEndian.PutUint64(p, uint64(len(r.cms)))
		return 8, nil
	case offset == r.size-8-int64(len(r.cms)) && len(p) == len(r.cms):
		return copy(p, r.cms), nil
	default:
		return 0, errors.New("certificate extraction attempted to read firmware payload")
	}
}

func TestCMSReaderIsBoundedAndDoesNotReadFirmwarePayload(t *testing.T) {
	reader := &cmsOnlyReader{size: MaxBytes, cms: []byte{0x30, 0}}
	got, err := readBundleCMS(reader, reader.size)
	if err != nil || !bytes.Equal(got, reader.cms) || reader.reads != 3 {
		t.Fatal(got, err, reader.reads)
	}
	for _, size := range []int64{0, 8, 12, -1, MaxBytes + 1} {
		reader.reads = 0
		if _, err := readBundleCMS(reader, size); err == nil || reader.reads != 0 {
			t.Fatal("invalid size read or accepted", size, err, reader.reads)
		}
	}
	for _, length := range []uint64{0, maxCMSBytes + 1, ^uint64(0), 100} {
		data := make([]byte, 32)
		copy(data, "hsqs")
		binary.BigEndian.PutUint64(data[len(data)-8:], length)
		if _, err := readBundleCMS(bytes.NewReader(data), int64(len(data))); err == nil {
			t.Fatal("invalid trailer accepted", length)
		}
	}
	good := syntheticBundle([]byte{0x30, 0})
	if _, err := readBundleCMS(bytes.NewReader(good[:len(good)-1]), int64(len(good))); !errors.Is(err, io.EOF) {
		t.Fatal("truncated read not reported", err)
	}
	good[0] = 0
	if _, err := readBundleCMS(bytes.NewReader(good), int64(len(good))); err == nil {
		t.Fatal("unrecognized bundle header accepted")
	}
}

func TestCheckAttributes(t *testing.T) {
	type set struct {
		Type   asn1.ObjectIdentifier
		Values []asn1.ObjectIdentifier `asn1:"set"`
	}
	type sequence struct {
		Type   asn1.ObjectIdentifier
		Values []asn1.ObjectIdentifier
	}
	attribute := func(v any) []byte {
		data, err := asn1.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	contentType := asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 3}
	if err := checkAttributes(attribute(set{contentType, []asn1.ObjectIdentifier{{1, 2, 3}}})); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"empty":            nil,
		"not an attribute": {0x00},
		"no values":        attribute(set{contentType, nil}),
		"values not a SET": attribute(sequence{contentType, []asn1.ObjectIdentifier{{1, 2, 3}}}),
		"truncated value":  {0x30, 0x07, 0x06, 0x02, 0x2a, 0x03, 0x31, 0x01, 0x00},
		"trailing field":   append(attribute(set{contentType, []asn1.ObjectIdentifier{{1, 2, 3}}})[:0:0], fieldAfterSet(t, attribute(set{contentType, []asn1.ObjectIdentifier{{1, 2, 3}}}))...),
	} {
		if err := checkAttributes(data); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// fieldAfterSet adds a NULL after the values SET of a DER attribute.
func fieldAfterSet(t *testing.T, attribute []byte) []byte {
	t.Helper()
	var raw asn1.RawValue
	if _, err := asn1.Unmarshal(attribute, &raw); err != nil {
		t.Fatal(err)
	}
	data, err := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: append(raw.Bytes, 5, 0)})
	if err != nil {
		t.Fatal(err)
	}
	return data
}
