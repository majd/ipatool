package cmd

import (
	"errors"

	"github.com/majd/ipatool/v2/pkg/appstore"
	"github.com/majd/ipatool/v2/pkg/log"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Purchase command", func() {
	It("accepts a platform flag with macOS help", func() {
		cmd := purchaseCmd()
		platform, err := cmd.Flags().GetString("platform")

		Expect(err).ToNot(HaveOccurred())
		Expect(platform).To(BeEmpty())
		Expect(cmd.Flag("platform").Usage).To(ContainSubstring("macos"))
	})

	DescribeTable("purchasing by app ID", func(flag string) {
		store := &fakePurchaseAppStore{}
		previousDependencies := dependencies
		DeferCleanup(func() { dependencies = previousDependencies })
		dependencies.Logger = log.NewLogger(log.Args{})

		cmd := purchaseCmdWithAppStore(func() appstore.AppStore { return store })
		cmd.SetArgs([]string{flag, "123456789", "--platform", "macos"})

		Expect(cmd.Execute()).To(Succeed())
		Expect(store.lookupCalls).To(BeZero())
		Expect(store.purchaseInput.App).To(Equal(appstore.App{ID: 123456789}))
		Expect(store.purchaseInput.Platform).To(Equal(appstore.PlatformMacOS))
	},
		Entry("accepts the long flag", "--app-id"),
		Entry("accepts the short flag", "-i"),
	)

	It("requires an app ID or bundle identifier before accessing the account", func() {
		cmd := purchaseCmdWithAppStore(func() appstore.AppStore {
			Fail("must not access the app store without a target")

			return nil
		})
		cmd.SetArgs([]string{})

		Expect(cmd.Execute()).To(MatchError("either the app ID or the bundle identifier must be specified"))
	})

	It("lets the bundle identifier override the app ID", func() {
		store := &fakePurchaseAppStore{}
		previousDependencies := dependencies
		DeferCleanup(func() { dependencies = previousDependencies })
		dependencies.Logger = log.NewLogger(log.Args{})

		cmd := purchaseCmdWithAppStore(func() appstore.AppStore { return store })
		cmd.SetArgs([]string{"-i", "123456789", "-b", "com.example.app"})

		Expect(cmd.Execute()).To(Succeed())
		Expect(store.lookupCalls).To(Equal(1))
		Expect(store.purchaseInput.App).To(Equal(appstore.App{ID: 42, BundleID: "com.example.app"}))
	})

	It("propagates macOS to lookup and purchase", func() {
		store := &fakePurchaseAppStore{}
		previousDependencies := dependencies
		DeferCleanup(func() { dependencies = previousDependencies })
		dependencies.Logger = log.NewLogger(log.Args{})

		cmd := purchaseCmdWithAppStore(func() appstore.AppStore { return store })
		cmd.SetArgs([]string{"--bundle-identifier", "com.example.mac", "--platform", "macos"})

		Expect(cmd.Execute()).To(Succeed())
		Expect(store.lookupInput.BundleID).To(Equal("com.example.mac"))
		Expect(store.lookupInput.Platform).To(Equal(appstore.PlatformMacOS))
		Expect(store.purchaseInput.Platform).To(Equal(appstore.PlatformMacOS))
		Expect(store.purchaseInput.App).To(Equal(appstore.App{ID: 42, BundleID: "com.example.mac"}))
	})

	It("reuses the account throughout purchase retries", func() {
		account := appstore.Account{
			Email:         "user@example.com",
			Password:      "password",
			PasswordToken: "expired-token",
			StoreFront:    "143441",
		}
		refreshedAccount := account
		refreshedAccount.PasswordToken = "refreshed-token"
		store := &fakePurchaseAppStore{
			account:        account,
			loginAccount:   refreshedAccount,
			purchaseErrors: []error{appstore.ErrPasswordTokenExpired, nil},
		}
		previousDependencies := dependencies
		DeferCleanup(func() { dependencies = previousDependencies })
		dependencies.Logger = log.NewLogger(log.Args{})

		cmd := purchaseCmdWithAppStore(func() appstore.AppStore { return store })
		cmd.SetArgs([]string{"--bundle-identifier", "com.example.app"})

		Expect(cmd.Execute()).To(Succeed())
		Expect(store.accountInfoCalls).To(Equal(1))
		Expect(store.loginInputs).To(Equal([]appstore.LoginInput{{Email: account.Email, Password: account.Password}}))
		Expect(store.lookupInputs).To(HaveLen(2))
		Expect(store.lookupInputs[0].Account).To(Equal(account))
		Expect(store.lookupInputs[1].Account).To(Equal(refreshedAccount))
		Expect(store.purchaseInputs).To(HaveLen(2))
		Expect(store.purchaseInputs[0].Account).To(Equal(account))
		Expect(store.purchaseInputs[1].Account).To(Equal(refreshedAccount))
	})

	It("returns an account read error before attempting a purchase", func() {
		store := &fakePurchaseAppStore{accountInfoError: errors.New("account unavailable")}
		cmd := purchaseCmdWithAppStore(func() appstore.AppStore { return store })
		cmd.SetArgs([]string{"--app-id", "42"})

		Expect(cmd.Execute()).To(MatchError(store.accountInfoError))
		Expect(store.accountInfoCalls).To(Equal(1))
		Expect(store.loginInputs).To(BeEmpty())
		Expect(store.lookupInputs).To(BeEmpty())
		Expect(store.purchaseInputs).To(BeEmpty())
	})
})

type fakePurchaseAppStore struct {
	account          appstore.Account
	accountInfoCalls int
	accountInfoError error
	loginAccount     appstore.Account
	loginInputs      []appstore.LoginInput
	lookupCalls      int
	lookupInput      appstore.LookupInput
	lookupInputs     []appstore.LookupInput
	purchaseErrors   []error
	purchaseInput    appstore.PurchaseInput
	purchaseInputs   []appstore.PurchaseInput
}

func (f *fakePurchaseAppStore) Login(input appstore.LoginInput) (appstore.LoginOutput, error) {
	f.loginInputs = append(f.loginInputs, input)

	return appstore.LoginOutput{Account: f.loginAccount}, nil
}

func (f *fakePurchaseAppStore) AccountInfo() (appstore.AccountInfoOutput, error) {
	f.accountInfoCalls++

	return appstore.AccountInfoOutput{Account: f.account}, f.accountInfoError
}

func (*fakePurchaseAppStore) Revoke() error { return nil }

func (f *fakePurchaseAppStore) Lookup(input appstore.LookupInput) (appstore.LookupOutput, error) {
	f.lookupCalls++
	f.lookupInput = input
	f.lookupInputs = append(f.lookupInputs, input)

	return appstore.LookupOutput{App: appstore.App{ID: 42, BundleID: input.BundleID}}, nil
}

func (*fakePurchaseAppStore) Search(input appstore.SearchInput) (appstore.SearchOutput, error) {
	return appstore.SearchOutput{}, nil
}

func (*fakePurchaseAppStore) OwnedApps(input appstore.OwnedAppsInput) (appstore.OwnedAppsOutput, error) {
	return appstore.OwnedAppsOutput{}, nil
}

func (f *fakePurchaseAppStore) Purchase(input appstore.PurchaseInput) error {
	f.purchaseInput = input
	f.purchaseInputs = append(f.purchaseInputs, input)

	index := len(f.purchaseInputs) - 1

	if index < len(f.purchaseErrors) && f.purchaseErrors[index] != nil {
		return f.purchaseErrors[index]
	}

	return nil
}

func (*fakePurchaseAppStore) Download(input appstore.DownloadInput) (appstore.DownloadOutput, error) {
	return appstore.DownloadOutput{}, nil
}

func (*fakePurchaseAppStore) ReplicateSinf(input appstore.ReplicateSinfInput) error { return nil }

func (*fakePurchaseAppStore) ListVersions(input appstore.ListVersionsInput) (appstore.ListVersionsOutput, error) {
	return appstore.ListVersionsOutput{}, nil
}

func (*fakePurchaseAppStore) GetVersionMetadata(input appstore.GetVersionMetadataInput) (appstore.GetVersionMetadataOutput, error) {
	return appstore.GetVersionMetadataOutput{}, nil
}

func (*fakePurchaseAppStore) Bag(input appstore.BagInput) (appstore.BagOutput, error) {
	return appstore.BagOutput{}, nil
}
