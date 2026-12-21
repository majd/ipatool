package storeauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func newTestTLSServer(serial int64) (*httptest.Server, *x509.Certificate) {
	GinkgoT().Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())

	cert, err := x509.ParseCertificate(der)
	Expect(err).NotTo(HaveOccurred())

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  key,
		}},
	}
	server.StartTLS()

	return server, cert
}

func TestStoreAuthentication(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Store Authentication")
}

var _ = Describe("local anisette state", func() {
	It("keeps TLS verification enabled and trusts the embedded Apple root", func() {
		transport, ok := NewHTTPClient(nil).Transport.(*http.Transport)
		Expect(ok).To(BeTrue())
		Expect(transport.TLSClientConfig.InsecureSkipVerify).To(BeFalse())
		Expect(transport.TLSClientConfig.MinVersion).To(Equal(uint16(tls.VersionTLS12)))
		Expect(transport.TLSClientConfig.RootCAs).NotTo(BeNil())

		root, err := appleRootCertificate()
		Expect(err).NotTo(HaveOccurred())
		Expect(validAppleRoot(root)).To(BeTrue())

		sum := sha256.Sum256(root.Raw)
		Expect(hex.EncodeToString(sum[:])).To(Equal(appleRootSHA256))
		Expect(isRootTrusted(root, transport.TLSClientConfig.RootCAs)).To(BeTrue())
	})

	It("does not depend on downloading the Apple root over the network", func() {
		var proxyRequests atomic.Int32

		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			proxyRequests.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer proxy.Close()

		GinkgoT().Setenv("HTTPS_PROXY", proxy.URL)
		GinkgoT().Setenv("HTTP_PROXY", proxy.URL)
		GinkgoT().Setenv("NO_PROXY", "127.0.0.1,localhost")

		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		_, err := sendMachineProvisioning(context.Background(), NewHTTPClient(nil), server.URL, make([]byte, 16), map[string]any{})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("download Apple root"))
		Expect(isUnknownAuthority(err)).To(BeTrue())
		Expect(proxyRequests.Load()).To(Equal(int32(0)))
	})

	It("installs the embedded Apple root onto plain HTTP clients idempotently", func() {
		client := &http.Client{}

		installed, err := installAppleRoot(client)
		Expect(err).NotTo(HaveOccurred())
		Expect(installed).To(BeTrue())

		transport, ok := client.Transport.(*http.Transport)
		Expect(ok).To(BeTrue())
		Expect(transport.TLSClientConfig.MinVersion).To(Equal(uint16(tls.VersionTLS12)))

		root, err := appleRootCertificate()
		Expect(err).NotTo(HaveOccurred())
		Expect(isRootTrusted(root, transport.TLSClientConfig.RootCAs)).To(BeTrue())

		installed, err = installAppleRoot(client)
		Expect(err).NotTo(HaveOccurred())
		Expect(installed).To(BeFalse())
	})

	It("preserves existing custom root certificates when installing a root", func() {
		serverA, certA := newTestTLSServer(1)
		defer serverA.Close()

		serverB, certB := newTestTLSServer(2)
		defer serverB.Close()

		existingPool := x509.NewCertPool()
		existingPool.AddCert(certA)

		client := &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
					RootCAs:    existingPool,
				},
			},
		}

		_, err := client.Get(serverB.URL)
		Expect(isUnknownAuthority(err)).To(BeTrue())

		installed, err := installRootCertificate(client, certB)
		Expect(err).NotTo(HaveOccurred())
		Expect(installed).To(BeTrue())

		respA, err := client.Get(serverA.URL)
		Expect(err).NotTo(HaveOccurred())
		Expect(respA.Body.Close()).To(Succeed())

		respB, err := client.Get(serverB.URL)
		Expect(err).NotTo(HaveOccurred())
		Expect(respB.Body.Close()).To(Succeed())
	})

	It("rejects unsupported custom HTTP transports when installing the Apple root", func() {
		client := &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return nil, nil
			}),
		}

		installed, err := installAppleRoot(client)
		Expect(installed).To(BeFalse())
		Expect(err).To(MatchError("apple authentication transport is unsupported"))
	})

	It("creates a fresh software identity", func() {
		state, err := decodeAnisetteState(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.Identifier).To(HaveLen(16))
		Expect(state.Provisioning).To(BeEmpty())
		Expect(state.RoutingInfo).To(BeZero())
	})

	It("rejects oversized persisted provisioning", func() {
		encoded, err := json.Marshal(anisetteState{Identifier: make([]byte, 16), Provisioning: make([]byte, anisetteLimit+1)})
		Expect(err).NotTo(HaveOccurred())
		_, err = decodeAnisetteState(encoded)
		Expect(err).To(MatchError("invalid persisted anisette state"))
	})

	It("builds the complete Apple header set", func() {
		state := &anisetteState{Identifier: []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, RoutingInfo: 123}
		headers := anisetteHeaders(state, []byte("otp"), []byte("mid"))
		Expect(headers.Get("X-Apple-I-MD")).To(Equal("b3Rw"))
		Expect(headers.Get("X-Apple-I-MD-M")).To(Equal("bWlk"))
		Expect(headers.Get("X-Apple-I-MD-RINFO")).To(Equal("123"))
		Expect(headers.Get("X-Mme-Device-Id")).To(Equal("00010203-0405-0607-0809-0a0b0c0d0e0f"))
		Expect(headers.Get("X-MMe-Client-Info")).To(Equal(anisetteClientInfo))
	})
})
