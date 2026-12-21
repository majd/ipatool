//nolint:wsl // Trust setup follows certificate validation order.
package storeauth

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	// appleRootSHA256 is the pinned SHA-256 fingerprint of Apple Root CA
	// (AppleIncRootCertificate.cer, valid 2006-04-25 through 2035-02-09).
	appleRootSHA256 = "b0b1730ecbc7ff4505142c49f1295e6eda6bcaed7e2c68c5be91b5a11001f024"

	appleRootPEM = `-----BEGIN CERTIFICATE-----
MIIEuzCCA6OgAwIBAgIBAjANBgkqhkiG9w0BAQUFADBiMQswCQYDVQQGEwJVUzET
MBEGA1UEChMKQXBwbGUgSW5jLjEmMCQGA1UECxMdQXBwbGUgQ2VydGlmaWNhdGlv
biBBdXRob3JpdHkxFjAUBgNVBAMTDUFwcGxlIFJvb3QgQ0EwHhcNMDYwNDI1MjE0
MDM2WhcNMzUwMjA5MjE0MDM2WjBiMQswCQYDVQQGEwJVUzETMBEGA1UEChMKQXBw
bGUgSW5jLjEmMCQGA1UECxMdQXBwbGUgQ2VydGlmaWNhdGlvbiBBdXRob3JpdHkx
FjAUBgNVBAMTDUFwcGxlIFJvb3QgQ0EwggEiMA0GCSqGSIb3DQEBAQUAA4IBDwAw
ggEKAoIBAQDkkakJH5HbHkdQ6wXtXnmELes2oldMVeyLGYne+Uts9QerIjAC6Bg+
+FAJ039BqJj50cpmnCRrEdCju+QbKsMflZ56DKRHi1vUFjczy8QPTc4UadHJGXL1
XQ7Vf1+b8iUDulWPTV0N8WQ1IxVLFVkds5T39pyez1C6wVhQZ48ItCD3y6wsIG9w
tj8BMIy3Q88PnT3zK0koGsj+zrW5DtleHNbLPbU6rfQPDgCSC7EhFi501TwN22IW
q6NxkkdTVcGvL0Gz+PvjcM3mo0xFfh9Ma1CWQYnEdGILEINBhzOKgbEwWOxaBDKM
aLOPHd5lc/9nXmW8Sdh2nzMUZaF3lMktAgMBAAGjggF6MIIBdjAOBgNVHQ8BAf8E
BAMCAQYwDwYDVR0TAQH/BAUwAwEB/zAdBgNVHQ4EFgQUK9BpR5R2Cf70a40uQKb3
R01/CF4wHwYDVR0jBBgwFoAUK9BpR5R2Cf70a40uQKb3R01/CF4wggERBgNVHSAE
ggEIMIIBBDCCAQAGCSqGSIb3Y2QFATCB8jAqBggrBgEFBQcCARYeaHR0cHM6Ly93
d3cuYXBwbGUuY29tL2FwcGxlY2EvMIHDBggrBgEFBQcCAjCBthqBs1JlbGlhbmNl
IG9uIHRoaXMgY2VydGlmaWNhdGUgYnkgYW55IHBhcnR5IGFzc3VtZXMgYWNjZXB0
YW5jZSBvZiB0aGUgdGhlbiBhcHBsaWNhYmxlIHN0YW5kYXJkIHRlcm1zIGFuZCBj
b25kaXRpb25zIG9mIHVzZSwgY2VydGlmaWNhdGUgcG9saWN5IGFuZCBjZXJ0aWZp
Y2F0aW9uIHByYWN0aWNlIHN0YXRlbWVudHMuMA0GCSqGSIb3DQEBBQUAA4IBAQBc
NplMLXi37Yyb3PN3m/J20ncwT8EfhYOFG5k9RzfyqZtAjizUsZAS2L70c5vu0mQP
y3lPNNiiPvl4/2vIB+x9OYOLUyDTOMSxv5pPCmv/K/xZpwUJfBdAVhEedNO3iyM7
R6PVbyTi69G3cN8PReEnyvFteO3ntRcXqNx+IjXKJdXZD9Zr1KIkIxH3oayPc4Fg
xhtbCS+SsvhESPBgOJ4V9T0mZyCKM2r3DYLP3uujL/lTaltkwGMzd/c6ByxW69oP
IQ7aunMZT7XZNn/Bh1XZp5m5MkL72NVxnn6hUrcbvZNCJBIqxw8dtk2cXmPIS4AX
UKqK1drk/NAJBzewdXUh
-----END CERTIFICATE-----`
)

var (
	appleRootOnce sync.Once
	appleRootCert *x509.Certificate
	appleRootErr  error
)

// NewHTTPClient returns the isolated client used for Apple authentication.
func NewHTTPClient(jar http.CookieJar) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    appleRootPool(nil),
	}

	return &http.Client{
		Transport: transport,
		Jar:       jar,
		Timeout:   30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func isUnknownAuthority(err error) bool {
	var unknown x509.UnknownAuthorityError

	return errors.As(err, &unknown)
}

func appleRootCertificate() (*x509.Certificate, error) {
	appleRootOnce.Do(func() {
		appleRootCert, appleRootErr = parseAppleRoot([]byte(appleRootPEM))
	})

	return appleRootCert, appleRootErr
}

func parseAppleRoot(pemData []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(pemData)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("decode embedded Apple root")
	}

	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse embedded Apple root: %w", err)
	}

	sum := sha256.Sum256(certificate.Raw)
	if !validAppleRoot(certificate) || hex.EncodeToString(sum[:]) != appleRootSHA256 {
		return nil, errors.New("embedded Apple root is invalid")
	}

	return certificate, nil
}

func appleRootPool(base *x509.CertPool) *x509.CertPool {
	certificate, err := appleRootCertificate()
	if err != nil {
		return base
	}

	return withRootCertificate(base, certificate)
}

func withRootCertificate(base *x509.CertPool, certificate *x509.Certificate) *x509.CertPool {
	var roots *x509.CertPool
	if base != nil {
		roots = base.Clone()
	} else {
		roots, _ = x509.SystemCertPool()
	}

	if roots == nil {
		roots = x509.NewCertPool()
	}

	roots.AddCert(certificate)

	return roots
}

func installAppleRoot(client *http.Client) (bool, error) {
	certificate, err := appleRootCertificate()
	if err != nil {
		return false, err
	}

	return installRootCertificate(client, certificate)
}

func installRootCertificate(client *http.Client, certificate *x509.Certificate) (bool, error) {
	if client == nil {
		return false, errors.New("apple authentication HTTP client is nil")
	}

	if certificate == nil {
		return false, errors.New("apple root certificate is nil")
	}

	baseTransport := client.Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}

	transport, ok := baseTransport.(*http.Transport)
	if !ok {
		return false, errors.New("apple authentication transport is unsupported")
	}

	var existingRoots *x509.CertPool
	if transport.TLSClientConfig != nil {
		existingRoots = transport.TLSClientConfig.RootCAs
	}

	if existingRoots != nil && isRootTrusted(certificate, existingRoots) {
		return false, nil
	}

	updated := transport.Clone()
	if updated.TLSClientConfig == nil {
		updated.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		updated.TLSClientConfig = updated.TLSClientConfig.Clone()
		if updated.TLSClientConfig.MinVersion < tls.VersionTLS12 {
			updated.TLSClientConfig.MinVersion = tls.VersionTLS12
		}
	}

	updated.TLSClientConfig.RootCAs = withRootCertificate(existingRoots, certificate)
	if client.Transport != nil {
		transport.CloseIdleConnections()
	}

	client.Transport = updated

	return true, nil
}

func isRootTrusted(certificate *x509.Certificate, roots *x509.CertPool) bool {
	if certificate == nil || roots == nil {
		return false
	}

	_, err := certificate.Verify(x509.VerifyOptions{
		Roots:       roots,
		CurrentTime: certificate.NotBefore.Add(time.Second),
	})

	return err == nil
}

func validAppleRoot(certificate *x509.Certificate) bool {
	if certificate == nil || !certificate.IsCA || !certificate.BasicConstraintsValid ||
		certificate.KeyUsage&x509.KeyUsageCertSign == 0 || certificate.Subject.CommonName != "Apple Root CA" ||
		!bytes.Equal(certificate.RawSubject, certificate.RawIssuer) {
		return false
	}

	for _, organization := range certificate.Subject.Organization {
		if organization == "Apple Inc." {
			return true
		}
	}

	return false
}
