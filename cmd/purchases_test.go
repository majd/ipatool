package cmd

import (
	"errors"

	"github.com/majd/ipatool/v2/pkg/appstore"
	"github.com/majd/ipatool/v2/pkg/log"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("List Purchases command", func() {
	DescribeTable("passes the platform filter to owned apps",
		func(value string, expected appstore.Platform) {
			store := &fakePurchasesAppStore{}
			previousDependencies := dependencies
			DeferCleanup(func() { dependencies = previousDependencies })
			dependencies.AppStore = store
			dependencies.Logger = log.NewLogger(log.Args{})
			cmd := listPurchasesCmd()
			cmd.SetArgs([]string{"--platform", value})

			Expect(cmd.Execute()).To(Succeed())
			Expect(store.input.Platform).To(Equal(expected))
		},
		Entry("all platforms by default", "", appstore.Platform("")),
		Entry("iOS alias", "ios", appstore.PlatformIPhone),
		Entry("iPadOS alias", "ipados", appstore.PlatformIPad),
		Entry("tvOS alias", "tvos", appstore.PlatformAppleTV),
		Entry("visionOS", "visionos", appstore.PlatformVisionOS),
		Entry("macOS", "macos", appstore.PlatformMacOS),
	)

	DescribeTable("rejects an invalid platform before accessing the account", func(value string) {
		cmd := listPurchasesCmd()
		Expect(cmd.Flags().Set("platform", value)).To(Succeed())
		Expect(cmd.PreRunE(cmd, nil)).To(MatchError(ContainSubstring("invalid platform")))
	},
		Entry("invalid value", "invalid"),
		Entry("unknown is output only", "unknown"),
		Entry("uppercase unknown", "UNKNOWN"),
	)

	It("uses the pagination defaults", func() {
		cmd := listPurchasesCmd()

		page, err := cmd.Flags().GetInt("page")
		Expect(err).ToNot(HaveOccurred())
		Expect(page).To(Equal(1))

		maxResults, err := cmd.Flags().GetInt("max-results")
		Expect(err).ToNot(HaveOccurred())
		Expect(maxResults).To(Equal(appstore.DefaultOwnedAppsLimit))
	})

	DescribeTable("rejects invalid pagination",
		func(flag, value, errorText string) {
			cmd := listPurchasesCmd()
			Expect(cmd.Flags().Set(flag, value)).To(Succeed())

			err := cmd.PreRunE(cmd, nil)
			Expect(err).To(MatchError(ContainSubstring(errorText)))
		},
		Entry("page below one", "page", "0", "page"),
		Entry("max results below one", "max-results", "0", "max results"),
		Entry("max results over limit", "max-results", "101", "100"),
	)

	It("is registered on the root command", func() {
		cmd, _, err := rootCmd().Find([]string{"list-purchases"})

		Expect(err).ToNot(HaveOccurred())
		Expect(cmd.Name()).To(Equal("list-purchases"))
	})

	It("reuses the account throughout list-purchases retries", func() {
		account := appstore.Account{
			Email:         "user@example.com",
			Password:      "password",
			PasswordToken: "expired-token",
			StoreFront:    "143441",
		}
		refreshedAccount := account
		refreshedAccount.PasswordToken = "refreshed-token"
		store := &fakePurchasesAppStore{
			account:         account,
			loginAccount:    refreshedAccount,
			ownedAppsErrors: []error{appstore.ErrPasswordTokenExpired, nil},
		}
		previousDependencies := dependencies
		DeferCleanup(func() { dependencies = previousDependencies })
		dependencies.AppStore = store
		dependencies.Logger = log.NewLogger(log.Args{})

		cmd := listPurchasesCmd()
		cmd.SetArgs([]string{})

		Expect(cmd.Execute()).To(Succeed())
		Expect(store.accountInfoCalls).To(Equal(1))
		Expect(store.loginInputs).To(Equal([]appstore.LoginInput{{Email: account.Email, Password: account.Password}}))
		Expect(store.ownedAppsInputs).To(HaveLen(2))
		Expect(store.ownedAppsInputs[0].Account).To(Equal(account))
		Expect(store.ownedAppsInputs[1].Account).To(Equal(refreshedAccount))
	})

	It("returns an account read error before listing purchases", func() {
		store := &fakePurchasesAppStore{accountInfoError: errors.New("account unavailable")}
		previousDependencies := dependencies
		DeferCleanup(func() { dependencies = previousDependencies })
		dependencies.AppStore = store

		cmd := listPurchasesCmd()
		cmd.SetArgs([]string{})

		Expect(cmd.Execute()).To(MatchError(store.accountInfoError))
		Expect(store.accountInfoCalls).To(Equal(1))
		Expect(store.loginInputs).To(BeEmpty())
		Expect(store.ownedAppsInputs).To(BeEmpty())
	})
})

type fakePurchasesAppStore struct {
	appstore.AppStore
	account          appstore.Account
	accountInfoCalls int
	accountInfoError error
	loginAccount     appstore.Account
	loginInputs      []appstore.LoginInput
	input            appstore.OwnedAppsInput
	ownedAppsErrors  []error
	ownedAppsInputs  []appstore.OwnedAppsInput
}

func (s *fakePurchasesAppStore) Login(input appstore.LoginInput) (appstore.LoginOutput, error) {
	s.loginInputs = append(s.loginInputs, input)

	return appstore.LoginOutput{Account: s.loginAccount}, nil
}

func (s *fakePurchasesAppStore) AccountInfo() (appstore.AccountInfoOutput, error) {
	s.accountInfoCalls++

	return appstore.AccountInfoOutput{Account: s.account}, s.accountInfoError
}

func (s *fakePurchasesAppStore) OwnedApps(input appstore.OwnedAppsInput) (appstore.OwnedAppsOutput, error) {
	s.input = input
	s.ownedAppsInputs = append(s.ownedAppsInputs, input)

	index := len(s.ownedAppsInputs) - 1

	if index < len(s.ownedAppsErrors) && s.ownedAppsErrors[index] != nil {
		return appstore.OwnedAppsOutput{}, s.ownedAppsErrors[index]
	}

	return appstore.OwnedAppsOutput{}, nil
}
