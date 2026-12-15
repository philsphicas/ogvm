package bundle

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"

	"github.com/philsphicas/ogvm/internal/fsutil"
)

// TrustedSigners are the SHA256 fingerprints (of the DER) of the firmware
// signing certificates ogvm trusts. They are pinned here, independently of
// any bundle: a bundle's own certificate is never trusted by itself. If
// Opengear rotates its signing key, a new ogvm release adds the new pin.
var TrustedSigners = []string{
	// OM2200 and CM8100 firmware.
	"436d5963ef504b8c82b897b8eaec5e8472a9f87b5f2ee782f4ab620170a69a1c",
}

// MaxBytes bounds a firmware bundle.
const MaxBytes int64 = 512 * 1024 * 1024

// maxCert bounds a certificate or signature.
const maxCert = 16384

// CertPin is the SHA256 of cert's DER.
func CertPin(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// EncodeCertificate returns cert as PEM.
func EncodeCertificate(cert *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

// ParseCertificate parses exactly one PEM certificate with an RSA key.
func ParseCertificate(data []byte) (*x509.Certificate, error) {
	if len(data) == 0 || len(data) > maxCert || !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) ||
		bytes.Count(data, []byte("-----BEGIN")) != 1 {
		return nil, errors.New("expected exactly one PEM certificate of at most 16384 bytes")
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("malformed or additional PEM data")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	if _, ok := cert.PublicKey.(*rsa.PublicKey); !ok {
		return nil, errors.New("the certificate does not have an RSA key")
	}
	return cert, nil
}

// VerifySignature checks an RSA PKCS #1 v1.5 SHA256 signature over content.
func VerifySignature(cert *x509.Certificate, content, signature []byte) error {
	sum := sha256.Sum256(content)
	return verifyDigest(cert, sum[:], signature)
}

func verifyDigest(cert *x509.Certificate, digest, signature []byte) error {
	key, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return errors.New("unsupported signing key")
	}
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest, signature); err != nil {
		return fmt.Errorf("signature rejected: %w", err)
	}
	return nil
}

// VerifyFile checks the detached signature in the file sig over the file
// file, as the firmware's boot loader checks its kernels.
func VerifyFile(cert *x509.Certificate, file, sig string) error {
	signature, err := fsutil.ReadRegular(sig, maxCert)
	if err != nil {
		return err
	}
	input, err := fsutil.OpenRegular(file, MaxBytes)
	if err != nil {
		return err
	}
	defer input.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(input, MaxBytes+1))
	if err != nil {
		return err
	}
	if n > MaxBytes {
		return fmt.Errorf("%s grew past %d bytes", file, MaxBytes)
	}
	if err := verifyDigest(cert, h.Sum(nil), signature); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}
