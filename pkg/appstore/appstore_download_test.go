package appstore

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	gohttp "net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/majd/ipatool/v2/internal/store"
	"github.com/majd/ipatool/v2/pkg/http"
	"github.com/majd/ipatool/v2/pkg/keychain"
	"github.com/majd/ipatool/v2/pkg/util/machine"
	"github.com/majd/ipatool/v2/pkg/util/operatingsystem"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"howett.net/plist"
)

type dummyFileInfo struct{}

func (d *dummyFileInfo) Name() string       { return "dummy" }
func (d *dummyFileInfo) Size() int64        { return 0 }
func (d *dummyFileInfo) Mode() fs.FileMode  { return 0 }
func (d *dummyFileInfo) ModTime() time.Time { return time.Time{} }
func (d *dummyFileInfo) IsDir() bool        { return false }
func (d *dummyFileInfo) Sys() interface{}   { return nil }

var _ = Describe("AppStore (Download)", func() {
	var (
		ctrl                 *gomock.Controller
		mockKeychain         *keychain.MockKeychain
		mockBagClient        *http.MockClient[bagResult]
		mockDownloadClient   *http.MockClient[downloadResult]
		mockPlatformClient   *http.MockClient[platformVersionLookupResult]
		mockStorefrontClient *http.MockClient[[]byte]
		mockPurchaseClient   *http.MockClient[purchaseResult]
		mockLoginClient      *http.MockClient[loginResult]
		mockHTTPClient       *http.MockClient[interface{}]
		mockOS               *operatingsystem.MockOperatingSystem
		mockMachine          *machine.MockMachine
		as                   AppStore
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		mockKeychain = keychain.NewMockKeychain(ctrl)
		mockBagClient = http.NewMockClient[bagResult](ctrl)
		mockDownloadClient = http.NewMockClient[downloadResult](ctrl)
		mockPlatformClient = http.NewMockClient[platformVersionLookupResult](ctrl)
		mockStorefrontClient = http.NewMockClient[[]byte](ctrl)
		mockLoginClient = http.NewMockClient[loginResult](ctrl)
		mockPurchaseClient = http.NewMockClient[purchaseResult](ctrl)
		mockHTTPClient = http.NewMockClient[interface{}](ctrl)
		mockOS = operatingsystem.NewMockOperatingSystem(ctrl)
		mockMachine = machine.NewMockMachine(ctrl)
		as = &appstore{
			keychain:               mockKeychain,
			bagClient:              mockBagClient,
			loginClient:            mockLoginClient,
			purchaseClient:         mockPurchaseClient,
			downloadClient:         mockDownloadClient,
			platformClient:         mockPlatformClient,
			storefrontClient:       mockStorefrontClient,
			storefrontCountryCodes: testStorefrontCountryCodes(),
			httpClient:             mockHTTPClient,
			machine:                mockMachine,
			os:                     mockOS,
		}
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	When("fails to read MAC address", func() {
		BeforeEach(func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("", errors.New(""))
		})

		It("returns error", func() {
			_, err := as.Download(DownloadInput{})
			Expect(err).To(HaveOccurred())
		})
	})

	When("request fails", func() {
		BeforeEach(func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Return(http.Result[downloadResult]{}, errors.New(""))
		})

		It("returns error", func() {
			_, err := as.Download(DownloadInput{})
			Expect(err).To(HaveOccurred())
		})
	})

	DescribeTable("suggests logging in when Store AMD state is not provisioned",
		func(state []byte) {
			as.(*appstore).authBackend = store.New(nil, nil)
			mockMachine.EXPECT().MacAddress().Return("00:11:22:33:44:55", nil)
			mockKeychain.EXPECT().Get(anisetteKeychainKey).Return(state, nil).Times(2)

			_, err := as.Download(DownloadInput{App: App{ID: 1641486558}})
			Expect(err).To(MatchError("failed to send http request: generate Store AMD proof: store AMD state is not provisioned; run 'ipatool auth login' to authenticate"))
		},
		Entry("missing state", nil),
		Entry("persisted identity without provisioning", []byte(`{"Identifier":"AAECAwQFBgcICQoLDA0ODw=="}`)),
	)

	When("request uses a custom pod", func() {
		const (
			testPod  = "42"
			testGUID = "001122334455"
		)

		BeforeEach(func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("00:11:22:33:44:55", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Do(func(req http.Request) {
					expectedURL := "https://p" + testPod + "-" + PrivateAppStoreAPIDomain + PrivateAppStoreAPIPathDownload + "?guid=" + testGUID
					Expect(req.URL).To(Equal(expectedURL))
				}).
				Return(http.Result[downloadResult]{}, errors.New(""))
		})

		It("sends the download request to the pod-specific host", func() {
			_, err := as.Download(DownloadInput{
				Account: Account{
					Pod: testPod,
				},
			})
			Expect(err).To(HaveOccurred())
		})
	})

	When("platform is AppleTV", func() {
		BeforeEach(func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("00:11:22:33:44:55", nil)

			mockPlatformClient.EXPECT().
				Send(gomock.Any()).
				Do(func(req http.Request) {
					parsedURL, err := url.Parse(req.URL)
					Expect(err).ToNot(HaveOccurred())
					Expect(parsedURL.Host).To(Equal("uclient-api.itunes.apple.com"))
					Expect(parsedURL.Query().Get("platform")).To(Equal("atv9"))
					Expect(parsedURL.Query().Get("cc")).To(Equal("us"))
				}).
				Return(http.Result[platformVersionLookupResult]{
					StatusCode: 200,
					Data: platformVersionLookupResult{
						Results: map[string]platformVersionLookupItem{
							"42": {
								Offers: []platformVersionLookupOffer{
									{
										Version: platformVersionLookupVersion{
											ExternalID: platformVersionExternalID("123456"),
										},
									},
								},
							},
						},
					},
				}, nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Do(func(req http.Request) {
					payload, ok := req.Payload.(*http.XMLPayload)
					Expect(ok).To(BeTrue())
					Expect(payload.Content["externalVersionId"]).To(Equal("123456"))
				}).
				Return(http.Result[downloadResult]{}, errors.New("request error"))
		})

		It("resolves and sends the tvOS external version id", func() {
			_, err := as.Download(DownloadInput{
				Account: Account{
					StoreFront: "143441",
				},
				App: App{
					ID: 42,
				},
				Platform: PlatformAppleTV,
			})
			Expect(err).To(HaveOccurred())
		})
	})

	It("pins the latest watchOS version before downloading", func() {
		mockMachine.EXPECT().MacAddress().Return("00:11:22:33:44:55", nil)
		gomock.InOrder(
			mockPlatformClient.EXPECT().Send(gomock.Any()).Do(func(req http.Request) {
				parsedURL, err := url.Parse(req.URL)
				Expect(err).ToNot(HaveOccurred())
				Expect(parsedURL.Query().Get("platform")).To(Equal("enterprisestore"))
				Expect(parsedURL.Query().Get("id")).To(Equal("6764448634"))
			}).Return(http.Result[platformVersionLookupResult]{StatusCode: 200, Data: platformVersionLookupResult{
				Results: map[string]platformVersionLookupItem{"6764448634": {Offers: []platformVersionLookupOffer{
					{Version: platformVersionLookupVersion{ExternalID: "885050618"}},
				}}},
			}}, nil),
			mockDownloadClient.EXPECT().Send(gomock.Any()).Do(func(req http.Request) {
				Expect(req.Payload.(*http.XMLPayload).Content).To(HaveKeyWithValue("externalVersionId", "885050618"))
			}).Return(http.Result[downloadResult]{Data: downloadResult{FailureType: FailureTypeLicenseNotFound}}, nil),
		)
		_, err := as.Download(DownloadInput{
			Account: Account{StoreFront: "143441"}, App: App{ID: 6764448634}, Platform: PlatformWatchOS,
		})
		Expect(err).To(MatchError(ErrLicenseRequired))
	})

	When("platform is visionOS", func() {
		It("resolves and sends the visionOS external version id", func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("00:11:22:33:44:55", nil)

			mockStorefrontClient.EXPECT().
				Send(gomock.Any()).
				Do(func(req http.Request) {
					parsedURL, err := url.Parse(req.URL)
					Expect(err).ToNot(HaveOccurred())
					Expect(parsedURL.Host).To(Equal("apps.apple.com"))
					Expect(parsedURL.Path).To(Equal("/us/app/id42"))
					Expect(parsedURL.Query().Get("platform")).To(Equal("vision"))
					Expect(req.Method).To(Equal(http.MethodGET))
					Expect(req.ResponseFormat).To(Equal(http.ResponseFormatRaw))
				}).
				Return(http.Result[[]byte]{
					StatusCode: 200,
					Data:       []byte(`<script type="application/json" id="serialized-server-data">[{"data":{"app":{"purchaseConfiguration":{"metricsPlatformDisplayStyle":"vision","appPlatforms":["vision"],"buyParams":"salableAdamId=42&appExtVrsId=987654"}}}}]</script>`),
				}, nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Do(func(req http.Request) {
					payload, ok := req.Payload.(*http.XMLPayload)
					Expect(ok).To(BeTrue())
					Expect(payload.Content["externalVersionId"]).To(Equal("987654"))
				}).
				Return(http.Result[downloadResult]{}, errors.New("request error"))

			_, err := as.Download(DownloadInput{
				Account: Account{
					StoreFront: "143441",
				},
				App: App{
					ID: 42,
				},
				Platform: PlatformVisionOS,
			})
			Expect(err).To(HaveOccurred())
		})

		It("uses an explicit external version id without a storefront lookup", func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("00:11:22:33:44:55", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Do(func(req http.Request) {
					payload, ok := req.Payload.(*http.XMLPayload)
					Expect(ok).To(BeTrue())
					Expect(payload.Content["externalVersionId"]).To(Equal("123456"))
				}).
				Return(http.Result[downloadResult]{}, errors.New("request error"))

			_, err := as.Download(DownloadInput{
				App: App{
					ID: 42,
				},
				Platform:          PlatformVisionOS,
				ExternalVersionID: "123456",
			})
			Expect(err).To(HaveOccurred())
		})
	})

	DescribeTable("platform uses the standard download request",
		func(platform Platform) {
			mockMachine.EXPECT().
				MacAddress().
				Return("00:11:22:33:44:55", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Do(func(req http.Request) {
					payload, ok := req.Payload.(*http.XMLPayload)
					Expect(ok).To(BeTrue())
					Expect(payload.Content).ToNot(HaveKey("externalVersionId"))
				}).
				Return(http.Result[downloadResult]{}, errors.New("request error"))

			_, err := as.Download(DownloadInput{
				Account: Account{
					StoreFront: "143441",
				},
				App: App{
					ID: 42,
				},
				Platform: platform,
			})
			Expect(err).To(HaveOccurred())
		},
		Entry("iPhone", PlatformIPhone),
		Entry("iPad", PlatformIPad),
	)

	When("password token is expired", func() {
		BeforeEach(func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Return(http.Result[downloadResult]{
					Data: downloadResult{
						FailureType: FailureTypePasswordTokenExpired,
					},
				}, nil)
		})

		It("returns error", func() {
			_, err := as.Download(DownloadInput{})
			Expect(err).To(HaveOccurred())
		})
	})

	When("Sign In to the iTunes Store", func() {
		BeforeEach(func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Return(http.Result[downloadResult]{
					Data: downloadResult{
						FailureType: FailureTypeSignInRequired,
					},
				}, nil)
		})

		It("returns error", func() {
			_, err := as.Download(DownloadInput{})
			Expect(err).To(HaveOccurred())
		})
	})

	When("license is missing", func() {
		BeforeEach(func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Return(http.Result[downloadResult]{
					Data: downloadResult{
						FailureType: FailureTypeLicenseNotFound,
					},
				}, nil)
		})

		It("returns error", func() {
			_, err := as.Download(DownloadInput{})
			Expect(err).To(HaveOccurred())
		})
	})

	When("store API returns error", func() {
		BeforeEach(func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("", nil)
		})

		When("response contains customer message", func() {
			BeforeEach(func() {
				mockDownloadClient.EXPECT().
					Send(gomock.Any()).
					Return(http.Result[downloadResult]{
						Data: downloadResult{
							FailureType:     "test-failure",
							CustomerMessage: errors.New("").Error(),
						},
					}, nil)
			})

			It("returns customer message as error", func() {
				_, err := as.Download(DownloadInput{})
				Expect(err).To(HaveOccurred())
			})
		})

		When("response does not contain customer message", func() {
			BeforeEach(func() {
				mockDownloadClient.EXPECT().
					Send(gomock.Any()).
					Return(http.Result[downloadResult]{
						Data: downloadResult{
							FailureType: "test-failure",
						},
					}, nil)
			})

			It("returns generic error", func() {
				_, err := as.Download(DownloadInput{})
				Expect(err).To(HaveOccurred())
			})
		})
	})

	When("store API returns no items", func() {
		BeforeEach(func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Return(http.Result[downloadResult]{
					StatusCode: gohttp.StatusOK,
					Data: downloadResult{
						Items: []downloadItemResult{},
					},
				}, nil)

			mockBagClient.EXPECT().
				Send(gomock.Any()).
				Return(http.Result[bagResult]{
					StatusCode: gohttp.StatusOK,
					Data:       validBagResult(),
				}, nil)
		})

		It("returns error", func() {
			_, err := as.Download(DownloadInput{})
			Expect(err).To(HaveOccurred())
		})
	})

	When("fails to resolve output path", func() {
		BeforeEach(func() {
			mockMachine.EXPECT().
				MacAddress().
				Return("", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Return(http.Result[downloadResult]{
					Data: downloadResult{
						Items: []downloadItemResult{{}},
					},
				}, nil)

			mockOS.EXPECT().
				Stat(gomock.Any()).
				Return(nil, errors.New(""))
		})

		It("returns error", func() {
			_, err := as.Download(DownloadInput{
				OutputPath: "test-out",
			})
			Expect(err).To(HaveOccurred())
		})
	})

	When("fails to download file", func() {
		BeforeEach(func() {

			mockOS.EXPECT().
				Getwd().
				Return("", nil)

			mockMachine.EXPECT().
				MacAddress().
				Return("", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Return(http.Result[downloadResult]{
					Data: downloadResult{
						Items: []downloadItemResult{{}},
					},
				}, nil)
		})

		When("fails to create download request", func() {
			BeforeEach(func() {
				mockHTTPClient.EXPECT().
					NewRequest("GET", gomock.Any(), nil).
					Return(nil, errors.New(""))
			})

			It("returns error", func() {
				_, err := as.Download(DownloadInput{})
				Expect(err).To(HaveOccurred())
			})
		})

		When("fails to open file", func() {
			BeforeEach(func() {
				mockHTTPClient.EXPECT().
					NewRequest("GET", gomock.Any(), nil).
					Return(nil, nil)

				mockOS.EXPECT().
					OpenFile(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(nil, errors.New(""))
			})

			It("returns error", func() {
				_, err := as.Download(DownloadInput{})
				Expect(err).To(HaveOccurred())
			})
		})

		When("fails to get file info", func() {
			BeforeEach(func() {
				mockHTTPClient.EXPECT().
					NewRequest("GET", gomock.Any(), nil).
					Return(nil, nil)

				mockOS.EXPECT().
					OpenFile(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(nil, nil)

				mockOS.EXPECT().
					Stat(gomock.Any()).
					Return(&dummyFileInfo{}, errors.New(""))

			})

			It("returns error", func() {
				_, err := as.Download(DownloadInput{})
				Expect(err).To(HaveOccurred())
			})
		})

		When("request fails", func() {
			BeforeEach(func() {
				mockHTTPClient.EXPECT().
					NewRequest("GET", gomock.Any(), nil).
					Return(&gohttp.Request{Header: map[string][]string{}}, nil)

				mockOS.EXPECT().
					OpenFile(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(nil, nil)

				mockOS.EXPECT().
					Stat(gomock.Any()).
					Return(&dummyFileInfo{}, nil)

				mockHTTPClient.EXPECT().
					Do(gomock.Any()).
					Return(&gohttp.Response{Body: io.NopCloser(strings.NewReader(""))}, errors.New(""))
			})

			It("returns error", func() {
				_, err := as.Download(DownloadInput{})
				Expect(err).To(HaveOccurred())
			})
		})

		When("fails to write data to file", func() {
			BeforeEach(func() {
				mockHTTPClient.EXPECT().
					NewRequest("GET", gomock.Any(), nil).
					Return(&gohttp.Request{Header: map[string][]string{}}, nil)

				mockOS.EXPECT().
					OpenFile(gomock.Any(), gomock.Any(), gomock.Any()).
					Return(nil, nil)

				mockOS.EXPECT().
					Stat(gomock.Any()).
					Return(&dummyFileInfo{}, nil)

				mockHTTPClient.EXPECT().
					Do(gomock.Any()).
					Return(&gohttp.Response{
						StatusCode:    gohttp.StatusOK,
						Body:          io.NopCloser(strings.NewReader("ping")),
						ContentLength: 4,
					}, nil)

			})

			It("returns error", func() {
				_, err := as.Download(DownloadInput{})
				Expect(err).To(HaveOccurred())
			})
		})

	})

	When("successfully downloads file", func() {
		var testFile *os.File

		BeforeEach(func() {
			var err error
			testFile, err = os.CreateTemp("", "test_file")
			Expect(err).ToNot(HaveOccurred())

			mockMachine.EXPECT().
				MacAddress().
				Return("", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Return(http.Result[downloadResult]{
					Data: downloadResult{
						Items: []downloadItemResult{
							{
								Metadata: map[string]interface{}{
									"bundleShortVersionString": "xyz",
								},
								Sinfs: []Sinf{
									{
										ID:   0,
										Data: []byte("test-sinf-data"),
									},
								},
							},
						},
					},
				}, nil)

			mockHTTPClient.EXPECT().
				NewRequest("GET", gomock.Any(), nil).
				Return(&gohttp.Request{Header: map[string][]string{}}, nil)

			mockOS.EXPECT().
				OpenFile(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(testFile, nil)

			mockOS.EXPECT().
				Stat(gomock.Any()).
				Return(&dummyFileInfo{}, nil)

			mockHTTPClient.EXPECT().
				Do(gomock.Any()).
				Return(&gohttp.Response{
					StatusCode:    gohttp.StatusOK,
					Body:          io.NopCloser(strings.NewReader("ping")),
					ContentLength: 4,
				}, nil)
		})

		AfterEach(func() {
			err := os.Remove(testFile.Name())
			Expect(err).ToNot(HaveOccurred())
		})

		It("writes data to file", func() {
			mockOS.EXPECT().
				Getwd().
				Return("", nil)

			_, err := as.Download(DownloadInput{})
			Expect(err).To(HaveOccurred())

			testData, err := os.ReadFile(testFile.Name())
			Expect(err).ToNot(HaveOccurred())
			Expect(string(testData)).To(Equal("ping"))
		})

		When("successfully applies patches", func() {
			var (
				tmpFile    *os.File
				outputPath string
			)

			BeforeEach(func() {

				var err error
				tmpFile, err = os.OpenFile(fmt.Sprintf("%s.tmp", testFile.Name()), os.O_CREATE|os.O_WRONLY, 0644)
				Expect(err).ToNot(HaveOccurred())

				outputPath = strings.TrimSuffix(tmpFile.Name(), ".tmp")

				mockOS.EXPECT().
					OpenFile(gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(os.OpenFile)

				mockOS.EXPECT().
					Stat(gomock.Any()).
					Return(&dummyFileInfo{}, nil)

				mockOS.EXPECT().
					Remove(tmpFile.Name()).
					Return(nil)

				zipFile := zip.NewWriter(tmpFile)
				w, err := zipFile.Create("Payload/Test.app/Info.plist")
				Expect(err).ToNot(HaveOccurred())

				info, err := plist.Marshal(map[string]interface{}{
					"CFBundleExecutable": "Test",
				}, plist.BinaryFormat)
				Expect(err).ToNot(HaveOccurred())

				_, err = w.Write(info)
				Expect(err).ToNot(HaveOccurred())

				err = zipFile.Close()
				Expect(err).ToNot(HaveOccurred())

				err = tmpFile.Close()
				Expect(err).ToNot(HaveOccurred())
			})

			AfterEach(func() {
				err := os.Remove(tmpFile.Name())
				Expect(err).ToNot(HaveOccurred())
			})

			It("succeeds", func() {
				out, err := as.Download(DownloadInput{
					OutputPath: outputPath,
				})
				Expect(err).ToNot(HaveOccurred())
				Expect(out.DestinationPath).ToNot(BeEmpty())
			})
		})
	})

	When("writing IPA purchase metadata", func() {
		const downloadInfoKey = "com.apple.iTunesStore.downloadInfo"

		account := Account{
			Email:               "buyer@example.com",
			DirectoryServicesID: "12345678901",
			StoreFront:          "143441-1,29",
			Name:                "Example Buyer",
		}

		downloadMetadata := func(item map[string]any, input DownloadInput) map[string]any {
			server, _, _ := testIPAServer(testIPA("1.0", nil, time.Time{}))
			defer server.Close()

			item["URL"] = server.URL
			response, err := plist.Marshal(map[string]any{"songList": []any{item}}, plist.XMLFormat)
			Expect(err).NotTo(HaveOccurred())
			var result downloadResult
			_, err = plist.Unmarshal(response, &result)
			Expect(err).NotTo(HaveOccurred())

			mockMachine.EXPECT().MacAddress().Return("00:11:22:33:44:55", nil)
			mockDownloadClient.EXPECT().Send(gomock.Any()).Return(http.Result[downloadResult]{
				StatusCode: gohttp.StatusOK, Data: result,
			}, nil)

			store := as.(*appstore)
			store.httpClient = newDownloadTestClient()
			store.os = operatingsystem.New()
			input.OutputPath = filepath.Join(GinkgoT().TempDir(), "app.ipa")
			input.Platform = PlatformIPhone
			input.ApplySinfs = true
			out, err := store.Download(input)
			Expect(err).NotTo(HaveOccurred())

			archive, err := zip.OpenReader(out.DestinationPath)
			Expect(err).NotTo(HaveOccurred())
			defer archive.Close()

			data, err := fs.ReadFile(archive, "iTunesMetadata.plist")
			Expect(err).NotTo(HaveOccurred())
			var metadata map[string]any
			format, err := plist.Unmarshal(data, &metadata)
			Expect(err).NotTo(HaveOccurred())
			Expect(format).To(Equal(plist.BinaryFormat))

			return metadata
		}

		DescribeTable("writes the alternate DSID from the saved login into the IPA account info", func(field, expected string) {
			var result loginResult
			Expect(http.DecodePropertyList([]byte(`<plist version="1.0"><dict>
				<key>dsPersonId</key><string>12345678901</string>
				`+field+`
				<key>passwordToken</key><string>fixture</string>
			</dict></plist>`), &result)).To(Succeed())
			mockLoginClient.EXPECT().Send(gomock.Any()).Return(http.Result[loginResult]{
				StatusCode: gohttp.StatusOK,
				Headers:    map[string]string{HTTPHeaderStoreFront: account.StoreFront},
				Data:       result,
			}, nil)

			store := as.(*appstore)
			store.keychain = &storefrontTestKeychain{}
			loggedIn, err := store.login(account.Email, "fixture", "", "001122334455", testAuthEndpoint, &stubActionSigner{})
			Expect(err).NotTo(HaveOccurred())
			Expect(loggedIn.AltDSID).To(Equal(expected))
			saved, err := store.AccountInfo()
			Expect(err).NotTo(HaveOccurred())
			Expect(saved.Account.AltDSID).To(Equal(expected))

			metadata := downloadMetadata(map[string]any{}, DownloadInput{Account: saved.Account, App: App{ID: 42}})
			info := metadata[downloadInfoKey].(map[string]any)
			Expect(info["accountInfo"]).To(HaveKeyWithValue("DSPersonID", uint64(12345678901)))
			Expect(metadata).NotTo(HaveKey("AltDSID"))
			if expected == "" {
				Expect(info["accountInfo"]).NotTo(HaveKey("AltDSID"))
			} else {
				Expect(info["accountInfo"]).To(HaveKeyWithValue("AltDSID", expected))
			}
		},
			Entry("string", "<key>altDsPersonId</key><string>synthetic-alt-id</string>", "synthetic-alt-id"),
			Entry("absent", "", ""),
			Entry("blank", "<key>altDsPersonId</key><string>  </string>", ""),
			Entry("non-string", "<key>altDsPersonId</key><integer>1234</integer>", ""),
		)

		It("records the purchaser when the Store only returns app metadata", func() {
			metadata := downloadMetadata(map[string]any{
				"metadata": map[string]any{"itemId": "6789012345", "bundleShortVersionString": "1.0"},
			}, DownloadInput{Account: account, App: App{ID: 6789012345}})

			Expect(metadata).To(HaveKeyWithValue("bundleShortVersionString", "1.0"))
			Expect(metadata).To(HaveKeyWithValue("apple-id", account.Email))
			Expect(metadata).To(HaveKeyWithValue("userName", account.Email))
			Expect(metadata[downloadInfoKey]).To(Equal(map[string]any{
				"accountInfo": map[string]any{
					"AppleID":           account.Email,
					"UserName":          account.Email,
					"AccountStoreFront": account.StoreFront,
					"DSPersonID":        uint64(12345678901),
					"DownloaderID":      uint64(12345678901),
					"PurchaserID":       uint64(12345678901),
				},
			}))
			Expect(metadata).To(HaveKeyWithValue("appleId", account.Email))
			Expect(metadata).To(HaveKeyWithValue("DSPersonID", uint64(12345678901)))
			Expect(metadata).To(HaveKeyWithValue("downloader-id", uint64(12345678901)))
			Expect(metadata).To(HaveKeyWithValue("purchaser-id", uint64(12345678901)))
			Expect(metadata).To(HaveKeyWithValue("itemId", uint64(6789012345)))
			Expect(metadata).NotTo(HaveKey("purchaseDate"))
		})

		It("keeps the purchase date returned alongside the item metadata", func() {
			metadata := downloadMetadata(map[string]any{
				"metadata":     map[string]any{"itemId": uint64(42)},
				"purchaseDate": "2023-01-02T03:04:05Z",
			}, DownloadInput{Account: account, App: App{ID: 42}})

			Expect(metadata).To(HaveKeyWithValue("purchaseDate", time.Date(2023, 1, 2, 3, 4, 5, 0, time.UTC)))
			Expect(metadata[downloadInfoKey]).To(HaveKeyWithValue("purchaseDate", "2023-01-02T03:04:05Z"))
		})

		It("preserves purchaser and family information provided by the Store", func() {
			downloader := account
			downloader.AltDSID = "downloader-alt-id"
			metadata := downloadMetadata(map[string]any{
				"metadata": map[string]any{
					"appleId":       "owner@example.com",
					"downloader-id": uint64(77),
					downloadInfoKey: map[string]any{
						"accountInfo":  map[string]any{"PurchaserID": uint64(42), "FamilyID": uint64(99), "AltDSID": "owner-alt-id"},
						"purchaseDate": "2023-01-02T03:04:05Z",
						"source":       "store",
					},
				},
			}, DownloadInput{Account: downloader})

			Expect(metadata).To(HaveKeyWithValue("appleId", "owner@example.com"))
			Expect(metadata).To(HaveKeyWithValue("purchaser-id", uint64(42)))
			Expect(metadata).To(HaveKeyWithValue("downloader-id", uint64(77)))
			info := metadata[downloadInfoKey].(map[string]any)
			Expect(info).To(HaveKeyWithValue("source", "store"))
			Expect(info).To(HaveKeyWithValue("purchaseDate", "2023-01-02T03:04:05Z"))
			Expect(info["accountInfo"]).To(HaveKeyWithValue("AppleID", "owner@example.com"))
			Expect(info["accountInfo"]).To(HaveKeyWithValue("AltDSID", "owner-alt-id"))
			Expect(info["accountInfo"]).To(HaveKeyWithValue("PurchaserID", uint64(42)))
			Expect(info["accountInfo"]).To(HaveKeyWithValue("DownloaderID", uint64(77)))
			Expect(info["accountInfo"]).To(HaveKeyWithValue("FamilyID", uint64(99)))
		})

		It("keeps the original purchase date and account on a redownload", func() {
			purchased := time.Date(2023, 1, 2, 3, 4, 5, 0, time.UTC)
			metadata := downloadMetadata(map[string]any{
				"metadata":     map[string]any{"apple-id": "original@example.com", "purchaseDate": purchased},
				"purchaseDate": "2024-01-02T03:04:05Z",
			}, DownloadInput{Account: account})

			Expect(metadata).To(HaveKeyWithValue("apple-id", "original@example.com"))
			Expect(metadata).To(HaveKeyWithValue("purchaseDate", purchased))
			Expect(metadata[downloadInfoKey]).To(HaveKeyWithValue("purchaseDate", "2023-01-02T03:04:05Z"))
		})

		It("uses the app ID and known purchase date when the item has no metadata", func() {
			purchased := time.Date(2023, 1, 2, 3, 4, 5, 0, time.UTC)
			metadata := downloadMetadata(map[string]any{}, DownloadInput{
				App:     App{ID: 6789012345, PurchaseDate: purchased},
				Account: Account{Email: "buyer@example.com", DirectoryServicesID: "invalid"},
			})

			Expect(metadata).To(HaveKeyWithValue("itemId", uint64(6789012345)))
			Expect(metadata).To(HaveKeyWithValue("purchaseDate", purchased))
			Expect(metadata).NotTo(HaveKey("DSPersonID"))
			Expect(metadata).NotTo(HaveKey("purchaser-id"))
			Expect(metadata).NotTo(HaveKey("downloader-id"))
			info := metadata[downloadInfoKey].(map[string]any)
			Expect(info).To(HaveKeyWithValue("purchaseDate", "2023-01-02T03:04:05Z"))
			Expect(info["accountInfo"]).To(Equal(map[string]any{
				"AppleID": "buyer@example.com", "UserName": "buyer@example.com",
			}))
		})
	})

	DescribeTable("validates explicit or catalog-resolved platforms before replacing the output",
		func(platform Platform, versionID string, fallback string, supportedPlatform string, succeeds bool) {
			tempDir := GinkgoT().TempDir()
			outputPath := filepath.Join(tempDir, "app.ipa")
			previousOutput := []byte("previous output")
			Expect(os.WriteFile(outputPath, previousOutput, 0600)).To(Succeed())

			packageBuffer := new(bytes.Buffer)
			packageWriter := zip.NewWriter(packageBuffer)
			infoWriter, err := packageWriter.Create("Payload/Test.app/Info.plist")
			Expect(err).ToNot(HaveOccurred())
			infoValues := map[string]interface{}{"CFBundleIdentifier": "com.example.app"}
			if supportedPlatform != "" {
				infoValues["CFBundleSupportedPlatforms"] = []string{supportedPlatform}
			}
			info, err := plist.Marshal(infoValues, plist.BinaryFormat)
			Expect(err).ToNot(HaveOccurred())
			_, err = infoWriter.Write(info)
			Expect(err).ToNot(HaveOccurred())
			Expect(packageWriter.Close()).To(Succeed())

			response := http.Result[downloadResult]{
				StatusCode: gohttp.StatusOK,
				Data: downloadResult{Items: []downloadItemResult{{
					URL:      "https://example.test/app.ipa",
					Metadata: map[string]interface{}{"bundleShortVersionString": "1.0"},
				}}},
			}
			mockMachine.EXPECT().MacAddress().Return("00:11:22:33:44:55", nil)
			if fallback != "" {
				bag := bagResult{URLBag: urlBag{RedownloadEndpoint: testRedownloadEndpoint, UpdateEndpoint: testUpdateEndpoint}}
				first := mockDownloadClient.EXPECT().Send(gomock.Any()).
					Return(http.Result[downloadResult]{StatusCode: gohttp.StatusOK}, nil)
				previous := mockBagClient.EXPECT().Send(gomock.Any()).After(first).
					Return(http.Result[bagResult]{StatusCode: gohttp.StatusOK, Data: bag}, nil)
				resolvedVersion := versionID
				if resolvedVersion == "" {
					resolvedVersion = "890598805"
					previous = mockPlatformClient.EXPECT().Send(gomock.Any()).After(previous).
						Return(http.Result[platformVersionLookupResult]{
							StatusCode: gohttp.StatusOK,
							Data: platformVersionLookupResult{Results: map[string]platformVersionLookupItem{
								"42": {Offers: []platformVersionLookupOffer{
									{Version: platformVersionLookupVersion{ExternalID: platformVersionExternalID(resolvedVersion)}},
								}},
							}},
						}, nil)
				}
				if fallback == "update" {
					previous = mockDownloadClient.EXPECT().Send(gomock.Any()).After(previous).
						Return(http.Result[downloadResult]{StatusCode: gohttp.StatusOK,
							Data: downloadResult{CustomerMessage: "“Messenger” No Longer Available"}}, nil)
					response.Data.Items[0].Metadata["itemId"] = uint64(42)
					response.Data.Items[0].Metadata["softwareVersionExternalIdentifier"] = resolvedVersion
					response.Data.Items[0].Metadata["softwareVersionBundleId"] = "com.example.app"
				}
				mockDownloadClient.EXPECT().Send(gomock.Any()).After(previous).
					Do(func(req http.Request) {
						Expect(req.Payload.(*http.XMLPayload).Content).To(HaveKeyWithValue("appExtVrsId", resolvedVersion))
					}).Return(response, nil)
			} else {
				mockDownloadClient.EXPECT().Send(gomock.Any()).Return(response, nil)
			}
			mockHTTPClient.EXPECT().NewRequest("GET", "https://example.test/app.ipa", nil).
				Return(&gohttp.Request{Header: gohttp.Header{}}, nil)
			mockHTTPClient.EXPECT().Do(gomock.Any()).Return(&gohttp.Response{
				StatusCode:    gohttp.StatusOK,
				Body:          io.NopCloser(bytes.NewReader(packageBuffer.Bytes())),
				ContentLength: int64(packageBuffer.Len()),
			}, nil)

			store := &appstore{
				downloadClient:         mockDownloadClient,
				bagClient:              mockBagClient,
				platformClient:         mockPlatformClient,
				httpClient:             mockHTTPClient,
				machine:                mockMachine,
				os:                     operatingsystem.New(),
				storefrontCountryCodes: testStorefrontCountryCodes(),
			}
			out, err := store.Download(DownloadInput{
				Account:           Account{StoreFront: "143441", Email: "test@example.com"},
				App:               App{ID: 42},
				OutputPath:        outputPath,
				Platform:          platform,
				ExternalVersionID: versionID,
			})
			if succeeds {
				Expect(err).ToNot(HaveOccurred())
				Expect(out.DestinationPath).To(Equal(outputPath))
				actual, readErr := os.ReadFile(outputPath)
				Expect(readErr).ToNot(HaveOccurred())
				Expect(actual).ToNot(Equal(previousOutput))
			} else {
				Expect(err).To(MatchError(ContainSubstring("failed to validate package platform")))
				Expect(out.DestinationPath).To(BeEmpty())
				Expect(os.ReadFile(outputPath)).To(Equal(previousOutput))
			}
			Expect(outputPath + ".tmp").ToNot(BeAnExistingFile())
		},
		Entry("legacy iPhone download accepts a missing declaration", PlatformIPhone, "", "", "", true),
		Entry("legacy iPad download accepts a missing declaration", PlatformIPad, "", "", "", true),
		Entry("legacy default redownload accepts a missing declaration", Platform(""), "", "redownload", "", true),
		Entry("legacy default update accepts a missing declaration", Platform(""), "", "update", "", true),
		Entry("legacy pinned update accepts a missing declaration", Platform(""), "18372", "update", "", true),
		Entry("iPhone accepts iOS", PlatformIPhone, "", "", "iPhoneOS", true),
		Entry("iPad accepts iOS", PlatformIPad, "", "", "iPhoneOS", true),
		Entry("iPhone rejects tvOS", PlatformIPhone, "", "", "AppleTVOS", false),
		Entry("iPad rejects tvOS", PlatformIPad, "", "", "AppleTVOS", false),
		Entry("iPhone rejects visionOS", PlatformIPhone, "", "", "XROS", false),
		Entry("a conflicting explicit version is rejected, not replaced", PlatformIPhone, "818970197", "", "AppleTVOS", false),
		Entry("default iOS fallback accepts iOS", Platform(""), "", "redownload", "iPhoneOS", true),
		Entry("default iOS fallback rejects tvOS", Platform(""), "", "redownload", "AppleTVOS", false),
		Entry("latest update accepts iOS", Platform(""), "", "update", "iPhoneOS", true),
		Entry("pinned update accepts iOS", Platform(""), "818970197", "update", "iPhoneOS", true),
		Entry("pinned update rejects tvOS", Platform(""), "818970197", "update", "AppleTVOS", false),
		Entry("pinned redownload preserves an unspecified platform", Platform(""), "818970197", "redownload", "AppleTVOS", true),
		Entry("normal unspecified-platform behavior is preserved", Platform(""), "", "", "AppleTVOS", true),
		Entry("an explicit tvOS version without a platform is preserved", Platform(""), "818970197", "", "AppleTVOS", true),
		Entry("explicit tvOS downloads still work", PlatformAppleTV, "818970197", "", "AppleTVOS", true),
		Entry("tvOS update accepts tvOS", PlatformAppleTV, "818970197", "update", "AppleTVOS", true),
		Entry("tvOS update rejects iOS", PlatformAppleTV, "818970197", "update", "iPhoneOS", false),
		Entry("tvOS update rejects visionOS", PlatformAppleTV, "818970197", "update", "XROS", false),
		Entry("watchOS accepts WatchOS", PlatformWatchOS, "818970197", "", "WatchOS", true),
		Entry("watchOS rejects iOS", PlatformWatchOS, "818970197", "", "iPhoneOS", false),
		Entry("watchOS rejects tvOS", PlatformWatchOS, "818970197", "", "AppleTVOS", false),
		Entry("watchOS redownload preserves the platform", PlatformWatchOS, "818970197", "redownload", "WatchOS", true),
		Entry("watchOS update accepts WatchOS", PlatformWatchOS, "818970197", "update", "WatchOS", true),
		Entry("watchOS update rejects iOS", PlatformWatchOS, "818970197", "update", "iPhoneOS", false),
		Entry("iPhone still rejects WatchOS", PlatformIPhone, "", "", "WatchOS", false),
	)

	Describe("macOS packages", func() {
		It("decrypts the downloaded package with in-memory machine identity and dpInfo", func() {
			tempDir := GinkgoT().TempDir()
			requestedPath := filepath.Join(tempDir, "custom-output.pkg")
			packageData := []byte("encrypted package")
			decryptedData := makeTestXAR([]byte("decrypted payload"), false)
			dpInfo := bytes.Repeat([]byte{0x42}, 88)
			decrypter := &fakeMacPackageDecrypter{output: decryptedData}

			mockMachine.EXPECT().
				MacAddress().
				Return("00:11:22:aa:bb:cc", nil)

			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Do(func(req http.Request) {
					payload := req.Payload.(*http.XMLPayload)
					Expect(payload.Content["guid"]).To(Equal("001122AABBCC"))
				}).
				Return(http.Result[downloadResult]{
					StatusCode: 200,
					Data: downloadResult{
						Items: []downloadItemResult{{
							URL:   "https://example.test/app.pkg",
							Sinfs: []Sinf{{DPInfo: dpInfo}},
							Metadata: map[string]interface{}{
								"bundleShortVersionString": "1.2.3",
								"software-platform":        "macos",
								"product-type":             "ios-app",
							},
						}},
					},
				}, nil)

			mockHTTPClient.EXPECT().
				NewRequest("GET", "https://example.test/app.pkg", nil).
				Return(&gohttp.Request{Header: gohttp.Header{}}, nil)
			mockHTTPClient.EXPECT().
				Do(gomock.Any()).
				Return(&gohttp.Response{
					StatusCode:    gohttp.StatusOK,
					Body:          io.NopCloser(bytes.NewReader(packageData)),
					ContentLength: int64(len(packageData)),
				}, nil)

			store := &appstore{
				downloadClient: mockDownloadClient,
				httpClient:     mockHTTPClient,
				machine:        mockMachine,
				os:             operatingsystem.New(),
				macDecrypterFactory: func(ctx context.Context, hardwareID, gotDPInfo []byte) (macPackageDecrypter, error) {
					Expect(ctx).ToNot(BeNil())
					Expect(hardwareID).To(Equal([]byte{0x00, 0x11, 0x22, 0xaa, 0xbb, 0xcc}))
					Expect(gotDPInfo).To(Equal(dpInfo))

					return decrypter, nil
				},
			}
			out, err := store.Download(DownloadInput{
				Context:           context.Background(),
				App:               App{ID: 42, BundleID: "com.example.mac"},
				OutputPath:        requestedPath,
				Platform:          PlatformMacOS,
				ExternalVersionID: "123456789",
			})

			Expect(err).ToNot(HaveOccurred())
			Expect(out).To(Equal(DownloadOutput{DestinationPath: requestedPath}))
			Expect(decrypter.input).To(Equal(packageData))
			Expect(os.ReadFile(requestedPath)).To(Equal(decryptedData))
			Expect(requestedPath + macDPInfoSuffix).ToNot(BeAnExistingFile())
			Expect(requestedPath + macHWInfoSuffix).ToNot(BeAnExistingFile())
		})

		It("downloads an iOS app available on macOS through the mobile package pipeline", func() {
			tempDir := GinkgoT().TempDir()
			requestedPath := filepath.Join(tempDir, "developer.apple.wwdc-Release_640199958_11.0.2.ipa")
			packageBuffer := new(bytes.Buffer)
			packageWriter := zip.NewWriter(packageBuffer)
			infoWriter, err := packageWriter.Create("Payload/Developer.app/Info.plist")
			Expect(err).ToNot(HaveOccurred())
			info, err := plist.Marshal(map[string]interface{}{
				"CFBundleExecutable":         "Developer",
				"CFBundleSupportedPlatforms": []string{"iPhoneOS"},
			}, plist.BinaryFormat)
			Expect(err).ToNot(HaveOccurred())
			_, err = infoWriter.Write(info)
			Expect(err).ToNot(HaveOccurred())
			Expect(packageWriter.Close()).To(Succeed())

			mockMachine.EXPECT().
				MacAddress().
				Return("00:11:22:aa:bb:cc", nil)
			mockDownloadClient.EXPECT().
				Send(gomock.Any()).
				Return(http.Result[downloadResult]{
					StatusCode: 200,
					Data: downloadResult{
						Items: []downloadItemResult{{
							URL: "https://example.test/developer.ipa",
							Sinfs: []Sinf{{
								ID:   0,
								Data: []byte("mobile sinf"),
							}},
							Metadata: map[string]interface{}{
								"bundleShortVersionString": "11.0.2",
								"software-platform":        "ios",
								"product-type":             "ios-app",
							},
						}},
					},
				}, nil)
			mockHTTPClient.EXPECT().
				NewRequest("GET", "https://example.test/developer.ipa", nil).
				Return(&gohttp.Request{Header: gohttp.Header{}}, nil)
			mockHTTPClient.EXPECT().
				Do(gomock.Any()).
				Return(&gohttp.Response{
					StatusCode:    gohttp.StatusOK,
					Body:          io.NopCloser(bytes.NewReader(packageBuffer.Bytes())),
					ContentLength: int64(packageBuffer.Len()),
				}, nil)

			store := &appstore{
				downloadClient: mockDownloadClient,
				httpClient:     mockHTTPClient,
				machine:        mockMachine,
				os:             operatingsystem.New(),
				macDecrypterFactory: func(context.Context, []byte, []byte) (macPackageDecrypter, error) {
					Fail("mobile packages must not initialize the macOS package decrypter")

					return nil, nil
				},
			}

			out, err := store.Download(DownloadInput{
				Context:           context.Background(),
				Account:           Account{Email: "test@example.com"},
				App:               App{ID: 640199958, BundleID: "developer.apple.wwdc-Release"},
				OutputPath:        tempDir,
				Platform:          PlatformMacOS,
				ExternalVersionID: "123456789",
			})

			Expect(err).ToNot(HaveOccurred())
			Expect(out.DestinationPath).To(Equal(requestedPath))
			Expect(out.Sinfs).To(Equal([]Sinf{{ID: 0, Data: []byte("mobile sinf")}}))
			Expect(requestedPath).To(BeAnExistingFile())
			Expect(requestedPath + macEncryptedStageSuffix).ToNot(BeAnExistingFile())
			Expect(requestedPath + macDecryptedStageSuffix).ToNot(BeAnExistingFile())
		})

		It("uses a pkg name derived from the generated package name", func() {
			store := &appstore{os: operatingsystem.New()}
			tempDir := GinkgoT().TempDir()

			packagePath, err := store.resolveDestinationPath(
				App{ID: 42, BundleID: "com.example.mac"},
				"1.2.3",
				tempDir,
				PlatformMacOS,
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(packagePath).To(Equal(filepath.Join(tempDir, "com.example.mac_42_1.2.3.pkg")))
		})

		It("preserves an explicit output path", func() {
			store := &appstore{os: operatingsystem.New()}
			tempDir := GinkgoT().TempDir()
			requestedPath := filepath.Join(tempDir, "custom-output")

			packagePath, err := store.resolveDestinationPath(App{}, "1.2.3", requestedPath, PlatformMacOS)
			Expect(err).ToNot(HaveOccurred())
			Expect(packagePath).To(Equal(requestedPath))
		})

		It("rejects a download response without dpInfo", func() {
			_, err := macDPInfo(nil)
			Expect(err).To(MatchError(ContainSubstring("dpInfo")))
		})

		It("rejects conflicting dpInfo values", func() {
			_, err := macDPInfo([]Sinf{{DPInfo: []byte("one")}, {DPInfo: []byte("two")}})
			Expect(err).To(MatchError(ContainSubstring("conflicting")))
		})
	})

	When("resuming a download without a progress bar", func() {
		It("appends the ranged response to the partial file", func() {
			testFile, err := os.CreateTemp("", "ipatool-download-*")
			Expect(err).ToNot(HaveOccurred())
			defer os.Remove(testFile.Name())

			_, err = testFile.WriteString("partial-")
			Expect(err).ToNot(HaveOccurred())
			_, err = testFile.Seek(0, io.SeekStart)
			Expect(err).ToNot(HaveOccurred())

			request := &gohttp.Request{Header: make(gohttp.Header)}
			info, err := testFile.Stat()
			Expect(err).ToNot(HaveOccurred())

			mockHTTPClient.EXPECT().
				NewRequest("GET", "https://example.com/app.ipa", nil).
				Return(request, nil)
			mockOS.EXPECT().
				OpenFile(testFile.Name(), os.O_CREATE|os.O_RDWR, os.FileMode(0644)).
				Return(testFile, nil)
			mockOS.EXPECT().
				Stat(testFile.Name()).
				Return(info, nil)
			mockHTTPClient.EXPECT().
				Do(gomock.AssignableToTypeOf(request)).
				DoAndReturn(func(request *gohttp.Request) (*gohttp.Response, error) {
					Expect(request.Header.Get("range")).To(Equal("bytes=8-"))

					return &gohttp.Response{
						StatusCode:    gohttp.StatusPartialContent,
						Header:        gohttp.Header{"Content-Range": []string{"bytes 8-16/17"}},
						ContentLength: 9,
						Body:          io.NopCloser(strings.NewReader("remainder")),
					}, nil
				})

			err = as.(*appstore).downloadFile(context.Background(), "https://example.com/app.ipa", testFile.Name(), nil)
			Expect(err).ToNot(HaveOccurred())

			data, err := os.ReadFile(testFile.Name())
			Expect(err).ToNot(HaveOccurred())
			Expect(string(data)).To(Equal("partial-remainder"))
		})
	})

	Describe("package platform validation", func() {
		writePackageWithInfoPlists := func(infoPlists map[string][]string) string {
			file, err := os.CreateTemp("", "ipatool-platform-*.ipa")
			Expect(err).ToNot(HaveOccurred())
			defer file.Close()

			zipFile := zip.NewWriter(file)
			for path, platforms := range infoPlists {
				w, err := zipFile.Create(path)
				Expect(err).ToNot(HaveOccurred())

				infoValues := map[string]interface{}{"CFBundleIdentifier": "com.example.app"}
				if platforms != nil {
					infoValues["CFBundleSupportedPlatforms"] = platforms
				}
				info, err := plist.Marshal(infoValues, plist.BinaryFormat)
				Expect(err).ToNot(HaveOccurred())

				_, err = w.Write(info)
				Expect(err).ToNot(HaveOccurred())
			}

			Expect(zipFile.Close()).To(Succeed())

			return file.Name()
		}
		writePackage := func(platforms []string) string {
			return writePackageWithInfoPlists(map[string][]string{
				"Payload/Test.app/Info.plist": platforms,
			})
		}

		It("accepts AppleTVOS packages", func() {
			path := writePackage([]string{"AppleTVOS"})
			defer os.Remove(path)

			err := (&appstore{}).validatePackagePlatform(path, PlatformAppleTV)
			Expect(err).ToNot(HaveOccurred())
		})

		DescribeTable("validates iOS packages",
			func(platform Platform, supportedPlatforms []string, succeeds bool) {
				path := writePackage(supportedPlatforms)
				defer os.Remove(path)

				err := (&appstore{}).validatePackagePlatform(path, platform)
				if succeeds {
					Expect(err).ToNot(HaveOccurred())
				} else {
					Expect(err).To(MatchError(ContainSubstring("iPhoneOS")))
				}
			},
			Entry("iPhone accepts iPhoneOS", PlatformIPhone, []string{"iPhoneOS"}, true),
			Entry("iPad accepts iPhoneOS", PlatformIPad, []string{"iPhoneOS"}, true),
			Entry("iPhone rejects AppleTVOS", PlatformIPhone, []string{"AppleTVOS"}, false),
			Entry("iPad rejects XROS", PlatformIPad, []string{"XROS"}, false),
			Entry("iPhone accepts a missing platform declaration", PlatformIPhone, nil, true),
			Entry("iPad accepts a missing platform declaration", PlatformIPad, nil, true),
			Entry("iPhone rejects an empty platform declaration", PlatformIPhone, []string{}, false),
			Entry("iPad rejects an empty platform declaration", PlatformIPad, []string{}, false),
		)

		DescribeTable("rejects missing declarations for other platforms",
			func(platform Platform) {
				path := writePackage(nil)
				defer os.Remove(path)

				Expect((&appstore{}).validatePackagePlatform(path, platform)).To(HaveOccurred())
			},
			Entry("tvOS", PlatformAppleTV),
			Entry("watchOS", PlatformWatchOS),
			Entry("visionOS", PlatformVisionOS),
		)

		It("rejects a package without a top-level app plist", func() {
			path := writePackageWithInfoPlists(map[string][]string{
				"Payload/Test.app/PlugIns/Legacy.app/Info.plist": nil,
			})
			defer os.Remove(path)

			Expect((&appstore{}).validatePackagePlatform(path, PlatformIPhone)).To(HaveOccurred())
		})

		DescribeTable("rejects malformed legacy app metadata",
			func(info string) {
				path := filepath.Join(GinkgoT().TempDir(), "app.ipa")
				buffer := new(bytes.Buffer)
				writer := zip.NewWriter(buffer)
				entry, err := writer.Create("Payload/Test.app/Info.plist")
				Expect(err).ToNot(HaveOccurred())
				_, err = io.WriteString(entry, info)
				Expect(err).ToNot(HaveOccurred())
				Expect(writer.Close()).To(Succeed())
				Expect(os.WriteFile(path, buffer.Bytes(), 0600)).To(Succeed())

				Expect((&appstore{}).validatePackagePlatform(path, PlatformIPhone)).To(
					MatchError(ContainSubstring("failed to decode info plist")))
			},
			Entry("invalid plist", "not a plist"),
			Entry("invalid declaration type", `<plist version="1.0"><dict><key>CFBundleSupportedPlatforms</key><integer>1</integer></dict></plist>`),
		)

		It("does not accept iOS support declared only by an embedded app", func() {
			path := writePackageWithInfoPlists(map[string][]string{
				"Payload/Test.app/Info.plist":                 {"AppleTVOS"},
				"Payload/Test.app/PlugIns/iOS.app/Info.plist": {"iPhoneOS"},
			})
			defer os.Remove(path)

			err := (&appstore{}).validatePackagePlatform(path, PlatformIPhone)
			Expect(err).To(MatchError(ContainSubstring("iPhoneOS")))
		})

		It("returns an error for packages without AppleTVOS support", func() {
			path := writePackage([]string{"iPhoneOS"})
			defer os.Remove(path)

			err := (&appstore{}).validatePackagePlatform(path, PlatformAppleTV)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("AppleTVOS"))
		})

		It("does not accept watchOS support declared only by an embedded app", func() {
			path := writePackageWithInfoPlists(map[string][]string{
				"Payload/Test.app/Info.plist":                 {"iPhoneOS"},
				"Payload/Test.app/Watch/Watch.app/Info.plist": {"WatchOS"},
			})
			defer os.Remove(path)

			err := (&appstore{}).validatePackagePlatform(path, PlatformWatchOS)
			Expect(err).To(MatchError("downloaded package does not declare WatchOS support"))
		})

		It("accepts XROS packages", func() {
			path := writePackage([]string{"XROS"})
			defer os.Remove(path)

			err := (&appstore{}).validatePackagePlatform(path, PlatformVisionOS)
			Expect(err).ToNot(HaveOccurred())
		})

		It("returns an error for packages without XROS support", func() {
			path := writePackage([]string{"iPhoneOS"})
			defer os.Remove(path)

			err := (&appstore{}).validatePackagePlatform(path, PlatformVisionOS)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("XROS"))
		})

		It("ignores supported platforms declared only by an embedded app", func() {
			path := writePackageWithInfoPlists(map[string][]string{
				"Payload/Test.app/Info.plist":                    {"iPhoneOS"},
				"Payload/Test.app/PlugIns/Vision.app/Info.plist": {"XROS"},
			})
			defer os.Remove(path)

			err := (&appstore{}).validatePackagePlatform(path, PlatformVisionOS)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("XROS"))
		})
	})
})

var _ = Describe("Downloading delisted tvOS apps", func() {
	var (
		platformClient *http.MockClient[platformVersionLookupResult]
		downloadClient *http.MockClient[downloadResult]
		bagClient      *http.MockClient[bagResult]
		httpClient     *http.MockClient[interface{}]
		store          *appstore
		input          DownloadInput
	)

	missingApp := platformVersionLookupResult{}
	missingOffers := platformVersionLookupResult{Results: map[string]platformVersionLookupItem{"42": {}}}
	missingVersion := platformVersionLookupResult{Results: map[string]platformVersionLookupItem{
		"42": {Offers: []platformVersionLookupOffer{{}}},
	}}

	BeforeEach(func() {
		ctrl := gomock.NewController(GinkgoT())
		platformClient = http.NewMockClient[platformVersionLookupResult](ctrl)
		downloadClient = http.NewMockClient[downloadResult](ctrl)
		bagClient = http.NewMockClient[bagResult](ctrl)
		httpClient = http.NewMockClient[interface{}](ctrl)
		mockMachine := machine.NewMockMachine(ctrl)
		mockMachine.EXPECT().MacAddress().Return("00:11:22:33:44:55", nil)
		store = &appstore{
			platformClient:         platformClient,
			downloadClient:         downloadClient,
			bagClient:              bagClient,
			httpClient:             httpClient,
			machine:                mockMachine,
			os:                     operatingsystem.New(),
			storefrontCountryCodes: testStorefrontCountryCodes(),
		}
		input = DownloadInput{
			Account:    Account{StoreFront: "143441"},
			App:        App{ID: 42},
			Platform:   PlatformAppleTV,
			OutputPath: filepath.Join(GinkgoT().TempDir(), "app.ipa"),
		}
	})

	DescribeTable("attempts downloads without a catalog offer and validates the package",
		func(catalog platformVersionLookupResult, redownload bool, supportedPlatform string) {
			previousOutput := []byte("previous output")
			Expect(os.WriteFile(input.OutputPath, previousOutput, 0600)).To(Succeed())
			packageBuffer := new(bytes.Buffer)
			writer := zip.NewWriter(packageBuffer)
			infoWriter, err := writer.Create("Payload/Test.app/Info.plist")
			Expect(err).ToNot(HaveOccurred())
			info, err := plist.Marshal(map[string]interface{}{
				"CFBundleSupportedPlatforms": []string{supportedPlatform},
			}, plist.BinaryFormat)
			Expect(err).ToNot(HaveOccurred())
			_, err = infoWriter.Write(info)
			Expect(err).ToNot(HaveOccurred())
			Expect(writer.Close()).To(Succeed())

			previous := platformClient.EXPECT().Send(gomock.Any()).Return(http.Result[platformVersionLookupResult]{
				StatusCode: gohttp.StatusOK, Data: catalog,
			}, nil)
			checkRequest := func(req http.Request) {
				payload := req.Payload.(*http.XMLPayload).Content
				Expect(payload).To(HaveKeyWithValue("salableAdamId", input.App.ID))
				Expect(payload).ToNot(HaveKey("externalVersionId"))
				Expect(payload).ToNot(HaveKey("appExtVrsId"))
			}
			if redownload {
				previous = downloadClient.EXPECT().Send(gomock.Any()).After(previous).Do(checkRequest).
					Return(http.Result[downloadResult]{StatusCode: gohttp.StatusOK}, nil)
				previous = bagClient.EXPECT().Send(gomock.Any()).After(previous).Return(http.Result[bagResult]{
					StatusCode: gohttp.StatusOK,
					Data:       bagResult{URLBag: urlBag{RedownloadEndpoint: testRedownloadEndpoint}},
				}, nil)
			}
			downloadClient.EXPECT().Send(gomock.Any()).After(previous).Do(checkRequest).Return(http.Result[downloadResult]{
				StatusCode: gohttp.StatusOK,
				Data: downloadResult{Items: []downloadItemResult{{
					URL:      "https://example.test/app.ipa",
					Metadata: map[string]interface{}{"bundleShortVersionString": "1.0"},
				}}},
			}, nil)
			httpClient.EXPECT().NewRequest("GET", "https://example.test/app.ipa", nil).
				Return(&gohttp.Request{Header: gohttp.Header{}}, nil)
			httpClient.EXPECT().Do(gomock.Any()).Return(&gohttp.Response{
				StatusCode:    gohttp.StatusOK,
				Body:          io.NopCloser(bytes.NewReader(packageBuffer.Bytes())),
				ContentLength: int64(packageBuffer.Len()),
			}, nil)

			out, err := store.Download(input)
			if supportedPlatform == "AppleTVOS" {
				Expect(err).ToNot(HaveOccurred())
				Expect(out.DestinationPath).To(Equal(input.OutputPath))
				Expect(store.validatePackagePlatform(out.DestinationPath, PlatformAppleTV)).To(Succeed())
			} else {
				Expect(err).To(MatchError(ContainSubstring("does not declare AppleTVOS support")))
				Expect(os.ReadFile(input.OutputPath)).To(Equal(previousOutput))
			}
			Expect(input.OutputPath + ".tmp").ToNot(BeAnExistingFile())
		},
		Entry("missing app", missingApp, false, "AppleTVOS"),
		Entry("missing offers", missingOffers, false, "AppleTVOS"),
		Entry("missing app with redownload", missingApp, true, "AppleTVOS"),
		Entry("wrong platform from volumeStore", missingApp, false, "iPhoneOS"),
		Entry("wrong platform from redownload", missingApp, true, "iPhoneOS"),
	)

	DescribeTable("preserves catalog failures", func(status int, catalog platformVersionLookupResult, sendErr error, message string) {
		platformClient.EXPECT().Send(gomock.Any()).Return(http.Result[platformVersionLookupResult]{
			StatusCode: status, Data: catalog,
		}, sendErr)

		_, err := store.Download(input)
		Expect(err).To(MatchError(ContainSubstring(message)))
	},
		Entry("network failure", 0, missingApp, errors.New("connection reset"), "connection reset"),
		Entry("invalid response", 200, missingApp, errors.New("invalid JSON"), "invalid JSON"),
		Entry("HTTP failure", 503, missingApp, nil, "platform version lookup request failed"),
		Entry("offer without version", 200, missingVersion, nil, "no external version id"),
	)

	It("preserves license errors after a missing catalog entry", func() {
		platformClient.EXPECT().Send(gomock.Any()).Return(http.Result[platformVersionLookupResult]{StatusCode: gohttp.StatusOK}, nil)
		downloadClient.EXPECT().Send(gomock.Any()).Return(http.Result[downloadResult]{
			StatusCode: gohttp.StatusOK,
			Data:       downloadResult{FailureType: FailureTypeLicenseNotFound},
		}, nil)

		_, err := store.Download(input)
		Expect(err).To(MatchError(ErrLicenseRequired))
	})

	It("uses an explicit tvOS version without consulting the catalog", func() {
		input.ExternalVersionID = "123456"
		downloadClient.EXPECT().Send(gomock.Any()).Do(func(req http.Request) {
			Expect(req.Payload.(*http.XMLPayload).Content).To(HaveKeyWithValue("externalVersionId", input.ExternalVersionID))
		}).Return(http.Result[downloadResult]{
			StatusCode: gohttp.StatusOK,
			Data:       downloadResult{FailureType: FailureTypeLicenseNotFound},
		}, nil)

		_, err := store.Download(input)
		Expect(err).To(MatchError(ErrLicenseRequired))
	})
})
