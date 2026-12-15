package bundle

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	_ "crypto/sha256"
	_ "crypto/sha512"
	"crypto/x509"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/philsphicas/ogvm/internal/fsutil"
)

// A plain RAUC bundle is a SquashFS image (the payload), then a detached CMS
// SignedData over the payload, then the CMS length as a big-endian uint64.
// RAUC verifies it with OpenSSL's CMS_verify against its keyring. ogvm does
// the same in Go, against the trust anchors it has pinned, and is at least
// as strict:
//
//   - As RAUC: the CMS is at most 64 KiB; the signer's certificate is valid
//     now and fit for signing (OpenSSL's default S/MIME signing purpose); the
//     trust anchor is self-issued; the payload's digest matches the signed
//     messageDigest attribute; and the signature over the signed attributes
//     verifies with the signer's key.
//   - As RAUC: the signer's digest algorithm is one the SignedData declares;
//     the CMS carries the signer's certificate; and the trust anchor has no
//     critical extension that OpenSSL does not handle.
//   - Stricter: the signer must be the trust anchor itself, not merely chain
//     to it; there is exactly one signer; signed attributes are required, each
//     attribute at most once, with exactly one data contentType and one
//     messageDigest; only SHA-256, SHA-384 or SHA-512 with RSA PKCS #1 v1.5 and
//     a key of at least 2048 bits are accepted; and the SquashFS image must lie
//     within the signed payload, so unsquashfs reads only signed bytes.
var (
	oidContentType   = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 3}
	oidMessageDigest = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 4}
	oidRSAEncryption = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 1}
	oidNetscapeType  = asn1.ObjectIdentifier{2, 16, 840, 1, 113730, 1, 1}
	oidKeyUsage      = asn1.ObjectIdentifier{2, 5, 29, 15}
	oidExtKeyUsage   = asn1.ObjectIdentifier{2, 5, 29, 37}
)

var cmsDigests = []struct {
	digest, signature asn1.ObjectIdentifier
	hash              crypto.Hash
}{
	{asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}, asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 11}, crypto.SHA256},
	{asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 2}, asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 12}, crypto.SHA384},
	{asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 3}, asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 13}, crypto.SHA512},
}

// Verify authenticates the plain RAUC bundle at path as signed by one of the
// certificates ogvm trusts (TrustedSigners), and returns that certificate.
func Verify(path string, now time.Time) (*x509.Certificate, error) {
	anchor, err := verify(path, TrustedSigners, now)
	if err != nil {
		return nil, fmt.Errorf("firmware bundle verification failed: %w", err)
	}
	return anchor, nil
}

func verify(path string, pins []string, now time.Time) (*x509.Certificate, error) {
	file, err := fsutil.OpenRegular(path, MaxBytes)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	data, err := readBundleCMS(file, info.Size())
	if err != nil {
		return nil, err
	}
	anchor, err := pinnedSigner(data, pins)
	if err != nil {
		return nil, err
	}
	return anchor, verifyPayload(file, info.Size(), data, anchor, now)
}

func verifyPayload(file io.ReaderAt, size int64, data []byte, anchor *x509.Certificate, now time.Time) error {
	payload := size - 8 - int64(len(data))
	if err := checkSquashfsExtent(file, payload); err != nil {
		return err
	}
	sd, err := parseCMS(data)
	if err != nil {
		return err
	}
	if err := checkTrustAnchor(anchor, now); err != nil {
		return err
	}
	signer := sd.signer
	if !signer.matches(anchor) {
		return errors.New("the bundle is not signed by the trusted certificate")
	}
	// OpenSSL takes the signer's certificate from the CMS.
	embedded := false
	for _, cert := range sd.certificates {
		if signer.matches(cert) {
			if !bytes.Equal(cert.Raw, anchor.Raw) {
				return errors.New("the bundle's signer certificate differs from the trusted certificate")
			}
			embedded = true
		}
	}
	if !embedded {
		return errors.New("the bundle does not carry the trusted signer certificate")
	}
	hash, digest, err := signedDigest(signer, anchor)
	if err != nil {
		return err
	}
	// OpenSSL digests the content with the declared algorithms only.
	if !slices.ContainsFunc(sd.digests, signer.digest.Equal) {
		return errors.New("the CMS signer's digest algorithm is not among the SignedData's digest algorithms")
	}
	h := hash.New()
	if n, err := io.Copy(h, io.NewSectionReader(file, 0, payload)); err != nil || n != payload {
		return fmt.Errorf("read the bundle payload: %d of %d bytes: %v", n, payload, err)
	}
	if !bytes.Equal(h.Sum(nil), digest) {
		return errors.New("the bundle payload does not match its signed digest")
	}
	return nil
}

// checkSquashfsExtent requires the SquashFS image (its bytes_used) to fit in
// the signed payload of payload bytes.
func checkSquashfsExtent(file io.ReaderAt, payload int64) error {
	var superblock [96]byte
	if payload < int64(len(superblock)) {
		return errors.New("the bundle payload is too small for a SquashFS image")
	}
	if _, err := file.ReadAt(superblock[:], 0); err != nil {
		return err
	}
	// bytes_used is at offset 40 in a SquashFS 4 superblock.
	if string(superblock[:4]) != "hsqs" || binary.LittleEndian.Uint16(superblock[28:30]) != 4 {
		return errors.New("the bundle payload is not a SquashFS 4 image")
	}
	if used := binary.LittleEndian.Uint64(superblock[40:48]); used > uint64(payload) {
		return errors.New("the SquashFS image extends beyond the signed payload")
	}
	return nil
}

// checkTrustAnchor applies to anchor what OpenSSL checks of a one-certificate
// chain with its default S/MIME signing purpose: the certificate is
// self-issued, valid at now, without critical extensions OpenSSL does not
// handle, and its key usage, extended key usage and Netscape certificate
// type, where present, allow signing.
func checkTrustAnchor(cert *x509.Certificate, now time.Time) error {
	if !bytes.Equal(cert.RawIssuer, cert.RawSubject) ||
		(len(cert.AuthorityKeyId) != 0 && len(cert.SubjectKeyId) != 0 && !bytes.Equal(cert.AuthorityKeyId, cert.SubjectKeyId)) {
		return errors.New("the trusted certificate is not self-issued")
	}
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return fmt.Errorf("the trusted certificate is not valid now (valid %s to %s)",
			cert.NotBefore.UTC().Format(time.RFC3339), cert.NotAfter.UTC().Format(time.RFC3339))
	}
	// Go records but does not reject unknown critical extensions; OpenSSL
	// rejects them, except the Netscape type it knows (checked below).
	for _, oid := range cert.UnhandledCriticalExtensions {
		if !oid.Equal(oidNetscapeType) {
			return fmt.Errorf("the trusted certificate has an unsupported critical extension %v", oid)
		}
	}
	hasEKU := false
	for _, ext := range cert.Extensions {
		switch {
		case ext.Id.Equal(oidExtKeyUsage):
			hasEKU = true
		case ext.Id.Equal(oidKeyUsage):
			if cert.KeyUsage&(x509.KeyUsageDigitalSignature|x509.KeyUsageContentCommitment) == 0 {
				return errors.New("the trusted certificate's key usage does not allow signing")
			}
		case ext.Id.Equal(oidNetscapeType):
			var bits asn1.BitString
			if rest, err := asn1.Unmarshal(ext.Value, &bits); err != nil || len(rest) != 0 {
				return errors.New("invalid Netscape certificate type")
			}
			// S/MIME (bit 2) or SSL client (bit 0), as OpenSSL accepts.
			if bits.At(2) == 0 && bits.At(0) == 0 {
				return errors.New("the trusted certificate's Netscape type does not allow S/MIME signing")
			}
		}
	}
	// Present but empty, extended key usage allows nothing.
	if hasEKU {
		for _, usage := range cert.ExtKeyUsage {
			if usage == x509.ExtKeyUsageEmailProtection {
				return nil
			}
		}
		return errors.New("the trusted certificate's extended key usage does not allow S/MIME signing")
	}
	return nil
}

// signedDigest verifies signer's signature over its signed attributes with
// cert's key and returns the digest algorithm and the signed messageDigest.
func signedDigest(signer cmsSigner, cert *x509.Certificate) (crypto.Hash, []byte, error) {
	var hash crypto.Hash
	for _, d := range cmsDigests {
		if signer.digest.Equal(d.digest) && signer.digestNull &&
			(signer.signatureAlgorithm.Equal(oidRSAEncryption) || signer.signatureAlgorithm.Equal(d.signature)) {
			hash = d.hash
		}
	}
	if hash == 0 || !signer.signatureNull {
		return 0, nil, fmt.Errorf("unsupported CMS digest %v or signature algorithm %v", signer.digest, signer.signatureAlgorithm)
	}
	key, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok || key.N.BitLen() < 2048 {
		return 0, nil, errors.New("the trusted certificate does not have an RSA key of at least 2048 bits")
	}
	if len(signer.signedAttrs) < 2 {
		return 0, nil, errors.New("the CMS signer has no signed attributes")
	}
	digest, err := messageDigest(signer.signedAttrs, hash.Size())
	if err != nil {
		return 0, nil, err
	}
	// The signature covers the attributes' DER with the SET OF tag, not the
	// [0] IMPLICIT tag they carry in the SignerInfo (RFC 5652 5.4).
	attributes := append([]byte{0x31}, signer.signedAttrs[1:]...)
	h := hash.New()
	h.Write(attributes)
	if err := rsa.VerifyPKCS1v15(key, hash, h.Sum(nil), signer.signature); err != nil {
		return 0, nil, errors.New("the CMS signature does not verify with the trusted certificate")
	}
	return hash, digest, nil
}

// messageDigest returns the messageDigest of the signed attributes (with
// their [0] tag), which must hold each attribute once, a contentType of data
// and a messageDigest of size bytes.
func messageDigest(signedAttrs []byte, size int) ([]byte, error) {
	var set asn1.RawValue
	if rest, err := asn1.Unmarshal(signedAttrs, &set); err != nil || len(rest) != 0 {
		return nil, errors.New("invalid CMS signed attributes")
	}
	seen := map[string]bool{}
	var contentType, digest []byte
	for remaining := set.Bytes; len(remaining) > 0; {
		attribute, err := derValue(&remaining, asn1.ClassUniversal, asn1.TagSequence, true)
		if err != nil {
			return nil, err
		}
		fields := attribute.Bytes
		oid, err := derOID(&fields)
		if err != nil {
			return nil, err
		}
		values, err := derValue(&fields, asn1.ClassUniversal, asn1.TagSet, true)
		if err != nil || len(fields) != 0 {
			return nil, errors.New("invalid CMS signed attribute")
		}
		if seen[oid.String()] {
			return nil, fmt.Errorf("CMS signed attribute %v appears more than once", oid)
		}
		seen[oid.String()] = true
		switch {
		case oid.Equal(oidContentType):
			contentType = values.Bytes
		case oid.Equal(oidMessageDigest):
			digest = values.Bytes
		}
	}
	if contentType == nil || !bytes.Equal(contentType, mustMarshal(oidData)) {
		return nil, errors.New("the CMS signed contentType is not data")
	}
	var value []byte
	if rest, err := asn1.Unmarshal(digest, &value); err != nil || len(rest) != 0 || len(value) != size {
		return nil, errors.New("the CMS signer has no single messageDigest of the expected size")
	}
	return value, nil
}

func mustMarshal(value any) []byte {
	b, err := asn1.Marshal(value)
	if err != nil {
		panic(err)
	}
	return b
}
