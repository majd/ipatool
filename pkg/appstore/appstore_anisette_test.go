package appstore

import (
	"context"
	"errors"
	"time"

	"github.com/byteness/keyring"
	"github.com/majd/ipatool/v2/internal/store"
	"github.com/majd/ipatool/v2/pkg/keychain"
	"github.com/majd/ipatool/v2/pkg/util/machine"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
)

type testAMDSession struct {
	closed bool
}

func (*testAMDSession) Headers(string, []byte) (map[string]string, []byte, error) {
	return map[string]string{"proof": "test"}, []byte("next"), nil
}

func (s *testAMDSession) Close() error {
	s.closed = true

	return nil
}

var _ = Describe("Shared Store AMD state", func() {
	const endpoint = "https://downloaddispatch.itunes.apple.com/r/redownload?guid=001122334455"

	var (
		chain  *keychain.MockKeychain
		client *appstore
	)

	BeforeEach(func() {
		ctrl := gomock.NewController(GinkgoT())
		chain = keychain.NewMockKeychain(ctrl)
		device := machine.NewMockMachine(ctrl)
		device.EXPECT().MacAddress().Return("00:11:22:33:44:55", nil).AnyTimes()
		client = &appstore{keychain: chain, machine: device, authBackend: store.New(nil, nil), stateDirectory: GinkgoT().TempDir()}
	})

	It("reports a keyring read failure instead of suggesting a new login", func() {
		failure := errors.New("keyring unavailable")
		chain.EXPECT().Get(anisetteKeychainKey).Return(nil, failure).AnyTimes()

		_, err := client.ListVersions(ListVersionsInput{App: App{ID: 1}})
		Expect(err).To(MatchError(failure))
	})

	It("retries a failed prewarm read before generating a proof", func() {
		gomock.InOrder(
			chain.EXPECT().Get(anisetteKeychainKey).Return(nil, errors.New("keyring busy")),
			chain.EXPECT().Get(anisetteKeychainKey).Return([]byte("invalid state"), nil),
		)

		_, err := client.GetVersionMetadata(GetVersionMetadataInput{App: App{ID: 1}, VersionID: "2"})
		Expect(err).To(MatchError(ContainSubstring("invalid persisted anisette state")))
	})

	It("discards a warmup when another client removes the saved state", func() {
		gomock.InOrder(
			chain.EXPECT().Get(anisetteKeychainKey).Return([]byte("invalid state"), nil),
			chain.EXPECT().Get(anisetteKeychainKey).Return(nil, keyring.ErrKeyNotFound),
		)
		client.prewarmStoreAMD(context.Background())

		_, err := client.ListVersions(ListVersionsInput{App: App{ID: 1}})
		Expect(err).To(MatchError(ContainSubstring("store AMD state is not provisioned")))
	})

	It("does not overwrite unreadable state during login", func() {
		failure := errors.New("keyring unavailable")
		client.anisetteState = []byte("previous")
		chain.EXPECT().Get(anisetteKeychainKey).Return(nil, failure)

		_, err := client.Login(LoginInput{})
		Expect(err).To(MatchError(failure))
	})

	It("skips speculative warmup while another client is updating state", func() {
		other := &appstore{stateDirectory: client.stateDirectory}
		unlock, err := other.lockAuthState(context.Background())
		Expect(err).NotTo(HaveOccurred())
		defer unlock()

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		client.prewarmStoreAMD(ctx)
		Expect(ctx.Err()).NotTo(HaveOccurred())
		Expect(client.amdWarmup).To(BeNil())
	})

	It("holds the lock through persistence and rejects a stale session after waiting", func() {
		other := NewAppStore(Args{Keychain: chain, StateDirectory: client.stateDirectory}).(*appstore)
		stale := &testAMDSession{}
		other.amdSession = stale
		other.anisetteState = []byte("previous")
		client.amdSession = &testAMDSession{}
		client.anisetteState = []byte("previous")
		hardwareID := make([]byte, 6)

		gomock.InOrder(
			chain.EXPECT().Get(anisetteKeychainKey).Return([]byte("previous"), nil),
			chain.EXPECT().Set(anisetteKeychainKey, []byte("next")).Do(func(string, []byte) {
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()

				_, err := other.storeAMDProof(ctx, endpoint, hardwareID)
				Expect(err).To(MatchError(context.DeadlineExceeded))
			}),
			chain.EXPECT().Get(anisetteKeychainKey).Return([]byte("next"), nil),
		)

		_, err := client.storeAMDProof(context.Background(), endpoint, hardwareID)
		Expect(err).NotTo(HaveOccurred())

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		_, err = other.storeAMDProof(ctx, endpoint, hardwareID)
		Expect(err).To(MatchError(ContainSubstring("invalid persisted anisette state")))
		Expect(stale.closed).To(BeTrue())
	})

	It("discards a session that advanced without saving its state", func() {
		failure := errors.New("keyring write failed")
		session := &testAMDSession{}
		client.amdSession = session
		client.anisetteState = []byte("previous")
		chain.EXPECT().Get(anisetteKeychainKey).Return([]byte("previous"), nil)
		chain.EXPECT().Set(anisetteKeychainKey, []byte("next")).Return(failure)

		_, err := client.storeAMDProof(context.Background(), endpoint, make([]byte, 6))
		Expect(err).To(MatchError(failure))
		Expect(session.closed).To(BeTrue())
		Expect(client.amdSession).To(BeNil())
	})

	It("does not rewrite unchanged provisioning data", func() {
		client.amdSession = &testAMDSession{}
		client.anisetteState = []byte("next")
		chain.EXPECT().Get(anisetteKeychainKey).Return([]byte("next"), nil)

		proof, err := client.storeAMDProof(context.Background(), endpoint, make([]byte, 6))
		Expect(err).NotTo(HaveOccurred())
		Expect(proof).To(HaveKey("proof"))
	})
})

var _ = Describe("Store AMD endpoint binding", func() {
	DescribeTable("origin-binds Store AMD proofs",
		func(endpoint string, allowed bool) {
			Expect(isStoreAMDCommerceURL(endpoint)).To(Equal(allowed))
		},
		Entry("volume Store", "https://buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/volumeStoreDownloadProduct?guid=001122334455", true),
		Entry("pod volume Store", "https://p42-buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/volumeStoreDownloadProduct?guid=001122334455", true),
		Entry("ent download", "https://downloaddispatch.itunes.apple.com/WebObjects/DownloadDispatch.woa/wa/ent/download?guid=001122334455", true),
		Entry("redownload", "https://downloaddispatch.itunes.apple.com/r/redownload?guid=001122334455", true),
		Entry("update", "https://downloaddispatch.itunes.apple.com/up/updateProduct?guid=001122334455", true),
		Entry("foreign host", "https://example.test/WebObjects/MZFinance.woa/wa/volumeStoreDownloadProduct?guid=001122334455", false),
		Entry("host suffix spoof", "https://p42-buy.itunes.apple.com.example.test/WebObjects/MZFinance.woa/wa/volumeStoreDownloadProduct?guid=001122334455", false),
		Entry("nonnumeric pod", "https://evil-buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/volumeStoreDownloadProduct?guid=001122334455", false),
		Entry("insecure scheme", "http://buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/volumeStoreDownloadProduct?guid=001122334455", false),
		Entry("userinfo", "https://user@buy.itunes.apple.com/WebObjects/MZFinance.woa/wa/volumeStoreDownloadProduct?guid=001122334455", false),
		Entry("unsupported port", "https://buy.itunes.apple.com:8443/WebObjects/MZFinance.woa/wa/volumeStoreDownloadProduct?guid=001122334455", false),
		Entry("encoded path", "https://downloaddispatch.itunes.apple.com/r/%72edownload?guid=001122334455", false),
		Entry("fragment", "https://downloaddispatch.itunes.apple.com/r/redownload?guid=001122334455#fragment", false),
		Entry("unexpected query", "https://downloaddispatch.itunes.apple.com/r/redownload?token=secret", false),
		Entry("unknown path", "https://downloaddispatch.itunes.apple.com/other?guid=001122334455", false),
	)
})
