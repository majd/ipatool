package emulator

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/majd/ipatool/v2/internal/sap/assets"
	"github.com/majd/ipatool/v2/internal/store/profile"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Runtime reuse", func() {
	DescribeTable("keeps interactive delegate handlers working after ResetForReuse", func(contentType, secondBody, expectedSubstring string) {
		ctx := context.Background()
		bundle, err := assets.LoadAppleMediaServices(ctx)
		Expect(err).NotTo(HaveOccurred())
		prepared, err := profile.Load(ctx)
		Expect(err).NotTo(HaveOccurred())
		guest, err := OpenVerified(ctx, bundle.AppleMediaServices, prepared)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(guest.Close)

		firstResponse, err := guest.Execute(Request{
			Operation:  "request",
			URL:        "https://buy.itunes.apple.com/request",
			Method:     http.MethodGet,
			HardwareID: []byte{0, 1, 2, 3, 4, 5},
			Transport: func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"status":0}`)),
				}, nil
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(firstResponse.Body.Close()).To(Succeed())

		Expect(guest.ShouldDiscard()).To(BeFalse())
		Expect(len(guest.callbacks)).To(BeNumerically(">", len(guest.persistentCallbacks)))
		guest.ResetForReuse()
		Expect(guest.callbacks).To(HaveLen(len(guest.persistentCallbacks)))
		guest.SetContext(ctx)

		for range 2 {
			response, err := guest.Execute(Request{
				Operation:  "request",
				URL:        "https://buy.itunes.apple.com/request",
				Method:     http.MethodPost,
				HardwareID: []byte{0, 1, 2, 3, 4, 5},
				Transport: func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{contentType}},
						Body:       io.NopCloser(strings.NewReader(secondBody)),
					}, nil
				},
			})
			Expect(err).NotTo(HaveOccurred())
			actual, err := io.ReadAll(response.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(response.Body.Close()).To(Succeed())
			Expect(string(actual)).To(ContainSubstring(expectedSubstring))

			Expect(guest.ShouldDiscard()).To(BeFalse())
			guest.ResetForReuse()
			Expect(guest.callbacks).To(HaveLen(len(guest.persistentCallbacks)))
			guest.SetContext(ctx)
		}
	},
		Entry("dialog response", "application/json", `{"status":0,"dialog":{"message":"Hello","explanation":"x","okButtonString":"OK"}}`, `"Hello"`),
		Entry("authentication response", "application/json", `{"failureType":"2034","customerMessage":"Sign in required","dialog":{"kind":"authorization","message":"Sign in required","explanation":"x","okButtonString":"OK"}}`, "Sign in required"),
	)

	It("clears per-request callbacks while preserving persistent method callbacks", func() {
		guest := &Runtime{
			callbacks: map[uint64]func(){
				0x1000: func() {},
				0x2000: func() {},
			},
			persistentCallbacks: map[uint64]func(){
				0x2000: func() {},
			},
		}

		guest.ResetForReuse()
		Expect(guest.callbacks).NotTo(HaveKey(uint64(0x1000)))
		Expect(guest.callbacks).To(HaveKey(uint64(0x2000)))
	})
})
