package bundle

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
)

// maxCMSBytes is RAUC's limit on a bundle signature (MAX_BUNDLE_SIGNATURE_SIZE).
const maxCMSBytes uint64 = 64 * 1024
const maxCMSCertificates = 8

var oidSignedData = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 2}
var oidData = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}

func readBundleCMS(reader io.ReaderAt, size int64) ([]byte, error) {
	if size < 13 || size > MaxBytes {
		return nil, errors.New("bundle size is outside the supported bounds")
	}
	var magic [4]byte
	if _, err := reader.ReadAt(magic[:], 0); err != nil {
		return nil, fmt.Errorf("read bundle header: %w", err)
	}
	if string(magic[:]) != "hsqs" {
		return nil, errors.New("the bundle is not a plain SquashFS RAUC bundle")
	}
	var trailer [8]byte
	if _, err := reader.ReadAt(trailer[:], size-8); err != nil {
		return nil, fmt.Errorf("read RAUC signature trailer: %w", err)
	}
	length := binary.BigEndian.Uint64(trailer[:])
	if length == 0 || length > maxCMSBytes || length > uint64(size-12) {
		return nil, errors.New("RAUC CMS signature length is invalid or exceeds 64 KiB")
	}
	data := make([]byte, int(length))
	if _, err := reader.ReadAt(data, size-8-int64(length)); err != nil {
		return nil, fmt.Errorf("read bounded CMS signature: %w", err)
	}
	return data, nil
}

// The CMS is parsed here with bounds on every field; verifyBundle
// (bundle_verify.go) checks its signature over the bundle payload.
func derValue(data *[]byte, class, tag int, compound bool) (asn1.RawValue, error) {
	var value asn1.RawValue
	rest, err := asn1.Unmarshal(*data, &value)
	if err != nil {
		return value, fmt.Errorf("invalid CMS DER: %w", err)
	}
	if value.Class != class || value.Tag != tag || value.IsCompound != compound {
		return value, fmt.Errorf("unsupported CMS field: expected class %d tag %d", class, tag)
	}
	*data = rest
	return value, nil
}

func derOID(data *[]byte) (asn1.ObjectIdentifier, error) {
	var oid asn1.ObjectIdentifier
	rest, err := asn1.Unmarshal(*data, &oid)
	if err != nil {
		return nil, fmt.Errorf("invalid CMS object identifier: %w", err)
	}
	*data = rest
	return oid, nil
}

func derVersion(data *[]byte) (int, error) {
	var version int
	rest, err := asn1.Unmarshal(*data, &version)
	if err != nil || (version != 1 && version != 3) {
		return 0, errors.New("unsupported CMS SignedData/SignerInfo version")
	}
	*data = rest
	return version, nil
}

// algorithm reads an AlgorithmIdentifier and returns its OID. nullParameters
// reports parameters that are absent or NULL, the only ones RSA PKCS #1 v1.5
// and SHA-2 take.
func algorithm(data *[]byte) (oid asn1.ObjectIdentifier, nullParameters bool, err error) {
	value, err := derValue(data, asn1.ClassUniversal, asn1.TagSequence, true)
	if err != nil {
		return nil, false, err
	}
	content := value.Bytes
	if oid, err = derOID(&content); err != nil {
		return nil, false, err
	}
	if len(content) == 0 {
		return oid, true, nil
	}
	var parameters asn1.RawValue
	rest, err := asn1.Unmarshal(content, &parameters)
	if err != nil || len(rest) != 0 {
		return nil, false, errors.New("invalid CMS algorithm parameters")
	}
	null := parameters.Class == asn1.ClassUniversal && parameters.Tag == asn1.TagNull && !parameters.IsCompound && len(parameters.Bytes) == 0
	return oid, null, nil
}

// cmsSigner is a SignerInfo: the signer's identity (issuer and serial, or
// subject key identifier) and what verifyBundle checks.
type cmsSigner struct {
	issuer []byte
	serial *big.Int
	keyID  []byte
	// digest is the digest algorithm, and digestNull whether its
	// parameters are absent or NULL.
	digest     asn1.ObjectIdentifier
	digestNull bool
	// signedAttrs is the DER of the signed attributes, as received with
	// their [0] IMPLICIT tag; nil if there are none.
	signedAttrs []byte
	// signatureAlgorithm and signatureNull are the signature algorithm
	// and whether its parameters are absent or NULL.
	signatureAlgorithm asn1.ObjectIdentifier
	signatureNull      bool
	signature          []byte
}

func signerIdentity(data []byte) (cmsSigner, error) {
	var signer cmsSigner
	value, err := derValue(&data, asn1.ClassUniversal, asn1.TagSequence, true)
	if err != nil || len(data) != 0 {
		return signer, errors.New("the CMS must have exactly one signer")
	}
	content := value.Bytes
	version, err := derVersion(&content)
	if err != nil {
		return signer, err
	}
	if version == 1 {
		sid, err := derValue(&content, asn1.ClassUniversal, asn1.TagSequence, true)
		if err != nil {
			return signer, err
		}
		fields := sid.Bytes
		issuer, err := derValue(&fields, asn1.ClassUniversal, asn1.TagSequence, true)
		if err != nil {
			return signer, err
		}
		rest, err := asn1.Unmarshal(fields, &signer.serial)
		if err != nil || len(rest) != 0 || signer.serial == nil || signer.serial.Sign() < 0 {
			return signer, errors.New("invalid CMS issuer/serial signer identifier")
		}
		signer.issuer = issuer.FullBytes
	} else {
		sid, err := derValue(&content, asn1.ClassContextSpecific, 0, false)
		if err != nil || len(sid.Bytes) == 0 || len(sid.Bytes) > 64 {
			return signer, errors.New("invalid CMS subject-key identifier")
		}
		signer.keyID = sid.Bytes
	}
	if signer.digest, signer.digestNull, err = algorithm(&content); err != nil {
		return signer, err
	}
	if len(content) > 0 && content[0] == 0xa0 {
		attributes, err := derValue(&content, asn1.ClassContextSpecific, 0, true)
		if err != nil {
			return signer, err
		}
		signer.signedAttrs = attributes.FullBytes
	}
	if signer.signatureAlgorithm, signer.signatureNull, err = algorithm(&content); err != nil {
		return signer, err
	}
	signature, err := derValue(&content, asn1.ClassUniversal, asn1.TagOctetString, false)
	if err != nil || len(signature.Bytes) == 0 || len(signature.Bytes) > maxCert {
		return signer, errors.New("invalid CMS signature field")
	}
	signer.signature = signature.Bytes
	if len(content) > 0 && content[0] == 0xa1 {
		unsigned, err := derValue(&content, asn1.ClassContextSpecific, 1, true)
		if err != nil {
			return signer, err
		}
		if err := checkAttributes(unsigned.Bytes); err != nil {
			return signer, err
		}
	}
	if len(content) != 0 {
		return signer, errors.New("trailing CMS SignerInfo data")
	}
	return signer, nil
}

// checkAttributes requires the content of a SET OF Attribute: one or more
// attributes, each an OID and a non-empty SET of values.
func checkAttributes(data []byte) error {
	if len(data) == 0 {
		return errors.New("empty CMS attributes")
	}
	for len(data) > 0 {
		attribute, err := derValue(&data, asn1.ClassUniversal, asn1.TagSequence, true)
		if err != nil {
			return fmt.Errorf("invalid CMS attribute: %w", err)
		}
		fields := attribute.Bytes
		if _, err := derOID(&fields); err != nil {
			return fmt.Errorf("invalid CMS attribute type: %w", err)
		}
		values, err := derValue(&fields, asn1.ClassUniversal, asn1.TagSet, true)
		if err != nil || len(values.Bytes) == 0 || len(fields) != 0 {
			return errors.New("invalid CMS attribute values")
		}
		// Every value must be well-formed DER, with nothing left over.
		for rest := values.Bytes; len(rest) > 0; {
			var value asn1.RawValue
			if rest, err = asn1.Unmarshal(rest, &value); err != nil {
				return fmt.Errorf("invalid CMS attribute value: %w", err)
			}
		}
	}
	return nil
}

func (signer cmsSigner) matches(cert *x509.Certificate) bool {
	if len(signer.keyID) != 0 {
		return bytes.Equal(signer.keyID, cert.SubjectKeyId)
	}
	return bytes.Equal(signer.issuer, cert.RawIssuer) && signer.serial.Cmp(cert.SerialNumber) == 0
}

// cmsSignedData is a detached CMS SignedData over plain data with exactly one
// signer, as RAUC signs plain bundles.
type cmsSignedData struct {
	certificates []*x509.Certificate
	signer       cmsSigner
	// digests are the declared digest algorithms whose parameters are
	// absent or NULL.
	digests []asn1.ObjectIdentifier
}

func parseCMS(data []byte) (cmsSignedData, error) {
	var sd cmsSignedData
	fail := func(err error) (cmsSignedData, error) { return cmsSignedData{}, err }
	if len(data) == 0 || uint64(len(data)) > maxCMSBytes {
		return fail(errors.New("CMS size is outside the supported bounds"))
	}
	root, err := derValue(&data, asn1.ClassUniversal, asn1.TagSequence, true)
	if err != nil || len(data) != 0 {
		return fail(errors.New("invalid or trailing CMS ContentInfo data"))
	}
	content := root.Bytes
	oid, err := derOID(&content)
	if err != nil || !oid.Equal(oidSignedData) {
		return fail(errors.New("CMS content is not SignedData"))
	}
	wrapper, err := derValue(&content, asn1.ClassContextSpecific, 0, true)
	if err != nil || len(content) != 0 {
		return fail(errors.New("invalid CMS SignedData wrapper"))
	}
	fields := wrapper.Bytes
	signed, err := derValue(&fields, asn1.ClassUniversal, asn1.TagSequence, true)
	if err != nil || len(fields) != 0 {
		return fail(errors.New("invalid or trailing CMS SignedData"))
	}
	fields = signed.Bytes
	if _, err := derVersion(&fields); err != nil {
		return fail(err)
	}
	digests, err := derValue(&fields, asn1.ClassUniversal, asn1.TagSet, true)
	if err != nil {
		return fail(err)
	}
	algorithms := digests.Bytes
	count := 0
	for len(algorithms) > 0 {
		count++
		if count > 8 {
			return fail(errors.New("too many CMS digest algorithms"))
		}
		oid, null, err := algorithm(&algorithms)
		if err != nil {
			return fail(err)
		}
		// OpenSSL sets up every declared digest and fails on one it
		// does not know.
		if !slices.ContainsFunc(cmsDigests, func(d struct {
			digest, signature asn1.ObjectIdentifier
			hash              crypto.Hash
		}) bool {
			return d.digest.Equal(oid)
		}) {
			return fail(fmt.Errorf("unsupported CMS digest algorithm %v", oid))
		}
		if null {
			sd.digests = append(sd.digests, oid)
		}
	}
	if count == 0 {
		return fail(errors.New("CMS digest algorithm set is empty"))
	}
	encapsulated, err := derValue(&fields, asn1.ClassUniversal, asn1.TagSequence, true)
	if err != nil {
		return fail(err)
	}
	payload := encapsulated.Bytes
	oid, err = derOID(&payload)
	if err != nil || !oid.Equal(oidData) || len(payload) != 0 {
		return fail(errors.New("the CMS must be detached, over plain data"))
	}
	set, err := derValue(&fields, asn1.ClassContextSpecific, 0, true)
	if err != nil {
		return fail(errors.New("CMS certificate set is missing or unsupported"))
	}
	remaining := set.Bytes
	certificates := make([]*x509.Certificate, 0, maxCMSCertificates)
	for len(remaining) > 0 {
		if len(certificates) == maxCMSCertificates {
			return fail(errors.New("CMS contains more than eight certificates"))
		}
		raw, err := derValue(&remaining, asn1.ClassUniversal, asn1.TagSequence, true)
		if err != nil || len(raw.FullBytes) > maxCert {
			return fail(errors.New("unsupported or oversized CMS certificate"))
		}
		cert, err := x509.ParseCertificate(raw.FullBytes)
		if err != nil {
			return fail(fmt.Errorf("invalid embedded X.509 certificate: %w", err))
		}
		certificates = append(certificates, cert)
	}
	if len(certificates) == 0 {
		return fail(errors.New("CMS certificate set is empty"))
	}
	signers, err := derValue(&fields, asn1.ClassUniversal, asn1.TagSet, true)
	if err != nil || len(fields) != 0 {
		return fail(errors.New("unsupported CMS fields or missing signer set"))
	}
	if sd.signer, err = signerIdentity(signers.Bytes); err != nil {
		return fail(err)
	}
	sd.certificates = certificates
	return sd, nil
}

// pinnedSigner returns the certificate in the CMS whose DER SHA256 is one of
// pins, which must be the sole signer's.
func pinnedSigner(data []byte, pins []string) (*x509.Certificate, error) {
	sd, err := parseCMS(data)
	if err != nil {
		return nil, err
	}
	signer := sd.signer
	var selected *x509.Certificate
	pinMatches, signerMatches := 0, 0
	for _, cert := range sd.certificates {
		if slices.Contains(pins, CertPin(cert)) {
			pinMatches++
			selected = cert
		}
		if signer.matches(cert) {
			signerMatches++
		}
	}
	if pinMatches == 0 {
		return nil, errors.New("the bundle is not signed by a certificate that ogvm trusts")
	}
	if pinMatches != 1 || signerMatches != 1 || !signer.matches(selected) {
		return nil, errors.New("ambiguous CMS certificates, or the trusted certificate is not the sole signer")
	}
	if _, ok := selected.PublicKey.(*rsa.PublicKey); !ok {
		return nil, errors.New("the trusted certificate does not have an RSA key")
	}
	return selected, nil
}
