package assets

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type failingBodyReader struct {
	err error
}

func (reader failingBodyReader) Read([]byte) (int, error) {
	return 0, reader.err
}

func (reader failingBodyReader) Close() error {
	return nil
}

func newTestAEAMetadata(symmetricKey []byte) (map[string][]byte, []byte) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())

	pkcs8, err := x509.MarshalPKCS8PrivateKey(privateKey)
	Expect(err).NotTo(HaveOccurred())

	pemKey := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: pkcs8,
	})

	ecdhPrivateKey, err := privateKey.ECDH()
	Expect(err).NotTo(HaveOccurred())

	kem := hpke.DHKEM(ecdh.P256())

	hpkePublicKey, err := kem.NewPublicKey(ecdhPrivateKey.PublicKey().Bytes())
	Expect(err).NotTo(HaveOccurred())

	encapsulation, sender, err := hpke.NewSender(hpkePublicKey, hpke.HKDFSHA256(), hpke.AES256GCM(), nil)
	Expect(err).NotTo(HaveOccurred())

	wrappedKey, err := sender.Seal(nil, symmetricKey)
	Expect(err).NotTo(HaveOccurred())

	responseJSON, err := json.Marshal(fcsResponse{
		EncRequest: base64.StdEncoding.EncodeToString(encapsulation),
		WrappedKey: base64.StdEncoding.EncodeToString(wrappedKey),
	})
	Expect(err).NotTo(HaveOccurred())

	metadata := map[string][]byte{
		"com.apple.wkms.fcs-key-url":  []byte("https://wkms-public.apple.com/fcs-keys/test-key"),
		"com.apple.wkms.fcs-response": responseJSON,
	}

	return metadata, pemKey
}

var _ = Describe("AEA FCS key download", func() {
	var (
		expectedKey []byte
		metadata    map[string][]byte
		pemKey      []byte
		waits       []time.Duration
	)

	BeforeEach(func() {
		expectedKey = bytes.Repeat([]byte{0x42}, 32)
		metadata, pemKey = newTestAEAMetadata(expectedKey)
		waits = nil

		previousWait := fcsKeyRetryWait
		DeferCleanup(func() {
			fcsKeyRetryWait = previousWait
		})

		fcsKeyRetryWait = func(ctx context.Context, delay time.Duration) bool {
			waits = append(waits, delay)

			return ctx.Err() == nil
		}
	})

	It("retries transient EOF errors with backoff and unwraps the symmetric key", func() {
		calls := 0

		var userAgents []string

		client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			calls++
			userAgents = append(userAgents, request.UserAgent())

			if calls == 1 {
				return nil, io.EOF
			}

			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(bytes.NewReader(pemKey)),
			}, nil
		})}

		key, err := resolveAEASymmetricKey(context.Background(), client, metadata)
		Expect(err).NotTo(HaveOccurred())
		Expect(key).To(Equal(expectedKey))
		Expect(calls).To(Equal(2))
		Expect(waits).To(Equal([]time.Duration{fcsKeyRetryDelay}))
		Expect(userAgents).To(Equal([]string{restoreImageUserAgent, restoreImageUserAgent}))
	})

	It("retries transient body read errors", func() {
		calls := 0

		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++

			if calls == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body:       failingBodyReader{err: io.ErrUnexpectedEOF},
				}, nil
			}

			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(bytes.NewReader(pemKey)),
			}, nil
		})}

		key, err := resolveAEASymmetricKey(context.Background(), client, metadata)
		Expect(err).NotTo(HaveOccurred())
		Expect(key).To(Equal(expectedKey))
		Expect(calls).To(Equal(2))
		Expect(waits).To(Equal([]time.Duration{fcsKeyRetryDelay}))
	})

	DescribeTable("retries transient HTTP error statuses",
		func(statusCode int, statusText string) {
			calls := 0

			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++

				if calls == 1 {
					return &http.Response{
						StatusCode: statusCode,
						Status:     statusText,
						Body:       io.NopCloser(bytes.NewReader(nil)),
					}, nil
				}

				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Body:       io.NopCloser(bytes.NewReader(pemKey)),
				}, nil
			})}

			key, err := resolveAEASymmetricKey(context.Background(), client, metadata)
			Expect(err).NotTo(HaveOccurred())
			Expect(key).To(Equal(expectedKey))
			Expect(calls).To(Equal(2))
			Expect(waits).To(Equal([]time.Duration{fcsKeyRetryDelay}))
		},
		Entry("429 Too Many Requests", http.StatusTooManyRequests, "429 Too Many Requests"),
		Entry("503 Service Unavailable", http.StatusServiceUnavailable, "503 Service Unavailable"),
	)

	It("returns the error after exhausting all retry attempts", func() {
		calls := 0

		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++

			return nil, io.EOF
		})}

		_, err := resolveAEASymmetricKey(context.Background(), client, metadata)
		Expect(err).To(MatchError(io.EOF))
		Expect(err).To(MatchError(ContainSubstring("download Apple FCS key")))
		Expect(calls).To(Equal(remoteReadAttempts))
		Expect(waits).To(Equal([]time.Duration{fcsKeyRetryDelay, 2 * fcsKeyRetryDelay}))
	})

	It("does not retry non-transient HTTP errors", func() {
		calls := 0

		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++

			return &http.Response{
				StatusCode: http.StatusForbidden,
				Status:     "403 Forbidden",
				Body:       io.NopCloser(bytes.NewReader(nil)),
			}, nil
		})}

		_, err := resolveAEASymmetricKey(context.Background(), client, metadata)
		Expect(err).To(MatchError(ContainSubstring("403 Forbidden")))
		Expect(calls).To(Equal(1))
		Expect(waits).To(BeEmpty())
	})

	It("does not perform a request when the context is already canceled", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		calls := 0

		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++

			return nil, io.EOF
		})}

		_, err := resolveAEASymmetricKey(ctx, client, metadata)
		Expect(err).To(MatchError(context.Canceled))
		Expect(calls).To(BeZero())
		Expect(waits).To(BeEmpty())
	})

	It("stops retrying when the context is canceled during a failed attempt", func() {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0

		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			cancel()

			return nil, io.EOF
		})}

		_, err := resolveAEASymmetricKey(ctx, client, metadata)
		Expect(err).To(HaveOccurred())
		Expect(calls).To(Equal(1))
		Expect(waits).To(BeEmpty())
	})

	It("stops retrying when the context is canceled during retry backoff", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		calls := 0

		fcsKeyRetryWait = func(waitCtx context.Context, delay time.Duration) bool {
			waits = append(waits, delay)
			cancel()

			return waitForRetry(waitCtx, time.Hour)
		}

		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++

			return nil, io.EOF
		})}

		_, err := resolveAEASymmetricKey(ctx, client, metadata)
		Expect(err).To(MatchError(context.Canceled))
		Expect(calls).To(Equal(1))
		Expect(waits).To(Equal([]time.Duration{fcsKeyRetryDelay}))
	})
})
