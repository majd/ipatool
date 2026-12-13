package cmd

import (
	"errors"

	"github.com/majd/ipatool/v2/pkg/appstore"
	"github.com/majd/ipatool/v2/pkg/log"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("List Versions command", func() {
	DescribeTable("passes the selected platform to lookup and version listing", func(args []string, expected appstore.Platform, lookup bool) {
		store := &fakeListVersionsAppStore{}
		previous := dependencies
		DeferCleanup(func() { dependencies = previous })
		dependencies.AppStore = store
		dependencies.Logger = log.NewLogger(log.Args{})
		cmd := ListVersionsCmd()
		cmd.SetArgs(args)
		Expect(cmd.Execute()).To(Succeed())
		Expect(store.input.Platform).To(Equal(expected))
		Expect(store.input.App.ID).To(Equal(int64(42)))
		Expect(store.lookupCalled).To(Equal(lookup))
		if lookup {
			Expect(store.lookupInput.Platform).To(Equal(expected))
		}
	},
		Entry("Mac bundle ID", []string{"-b", "com.example.mac", "--platform", "macos"}, appstore.PlatformMacOS, true),
		Entry("Mac app ID alias", []string{"-i", "42", "--platform", "mac"}, appstore.PlatformMacOS, false),
		Entry("default platform", []string{"-i", "42"}, appstore.Platform(""), false),
		Entry("iOS alias", []string{"-i", "42", "--platform", "ios"}, appstore.PlatformIPhone, false),
	)

	It("rejects unknown as a platform before accessing the account", func() {
		cmd := ListVersionsCmd()
		cmd.SetArgs([]string{"-i", "42", "--platform", "unknown"})
		Expect(cmd.Execute()).To(MatchError(`invalid platform "unknown"`))
	})

	It("reuses the account throughout list-versions retries", func() {
		account := appstore.Account{
			Email:         "user@example.com",
			Password:      "password",
			PasswordToken: "expired-token",
			StoreFront:    "143441",
		}
		refreshedAccount := account
		refreshedAccount.PasswordToken = "refreshed-token"
		store := &fakeListVersionsAppStore{
			account:            account,
			loginAccount:       refreshedAccount,
			listVersionsErrors: []error{appstore.ErrPasswordTokenExpired, nil},
		}
		previous := dependencies
		DeferCleanup(func() { dependencies = previous })
		dependencies.AppStore = store
		dependencies.Logger = log.NewLogger(log.Args{})

		cmd := ListVersionsCmd()
		cmd.SetArgs([]string{"-b", "com.example.app"})

		Expect(cmd.Execute()).To(Succeed())
		Expect(store.accountInfoCalls).To(Equal(1))
		Expect(store.loginInputs).To(Equal([]appstore.LoginInput{{Email: account.Email, Password: account.Password}}))
		Expect(store.lookupInputs).To(HaveLen(2))
		Expect(store.lookupInputs[0].Account).To(Equal(account))
		Expect(store.lookupInputs[1].Account).To(Equal(refreshedAccount))
		Expect(store.listVersionsInputs).To(HaveLen(2))
		Expect(store.listVersionsInputs[0].Account).To(Equal(account))
		Expect(store.listVersionsInputs[1].Account).To(Equal(refreshedAccount))
	})

	It("returns an account read error before listing versions", func() {
		store := &fakeListVersionsAppStore{accountInfoError: errors.New("account unavailable")}
		previous := dependencies
		DeferCleanup(func() { dependencies = previous })
		dependencies.AppStore = store

		cmd := ListVersionsCmd()
		cmd.SetArgs([]string{"-i", "42"})

		Expect(cmd.Execute()).To(MatchError(store.accountInfoError))
		Expect(store.accountInfoCalls).To(Equal(1))
		Expect(store.loginInputs).To(BeEmpty())
		Expect(store.lookupInputs).To(BeEmpty())
		Expect(store.listVersionsInputs).To(BeEmpty())
	})
})

type fakeListVersionsAppStore struct {
	appstore.AppStore
	account            appstore.Account
	accountInfoCalls   int
	accountInfoError   error
	loginAccount       appstore.Account
	loginInputs        []appstore.LoginInput
	input              appstore.ListVersionsInput
	listVersionsErrors []error
	listVersionsInputs []appstore.ListVersionsInput
	lookupInput        appstore.LookupInput
	lookupInputs       []appstore.LookupInput
	lookupCalled       bool
}

func (s *fakeListVersionsAppStore) Login(input appstore.LoginInput) (appstore.LoginOutput, error) {
	s.loginInputs = append(s.loginInputs, input)

	return appstore.LoginOutput{Account: s.loginAccount}, nil
}

func (s *fakeListVersionsAppStore) AccountInfo() (appstore.AccountInfoOutput, error) {
	s.accountInfoCalls++

	return appstore.AccountInfoOutput{Account: s.account}, s.accountInfoError
}

func (s *fakeListVersionsAppStore) Lookup(input appstore.LookupInput) (appstore.LookupOutput, error) {
	s.lookupCalled = true
	s.lookupInput = input
	s.lookupInputs = append(s.lookupInputs, input)

	return appstore.LookupOutput{App: appstore.App{ID: 42, BundleID: input.BundleID}}, nil
}

func (s *fakeListVersionsAppStore) ListVersions(input appstore.ListVersionsInput) (appstore.ListVersionsOutput, error) {
	s.input = input
	s.listVersionsInputs = append(s.listVersionsInputs, input)

	index := len(s.listVersionsInputs) - 1

	if index < len(s.listVersionsErrors) && s.listVersionsErrors[index] != nil {
		return appstore.ListVersionsOutput{}, s.listVersionsErrors[index]
	}

	return appstore.ListVersionsOutput{ExternalVersionIdentifiers: []string{"123"}}, nil
}
