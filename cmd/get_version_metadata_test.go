package cmd

import (
	"errors"

	"github.com/majd/ipatool/v2/pkg/appstore"
	"github.com/majd/ipatool/v2/pkg/log"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Get Version Metadata command", func() {
	DescribeTable("passes the platform and exact version to metadata lookup", func(args []string, platform appstore.Platform, lookup bool) {
		store := &fakeVersionMetadataAppStore{}
		previous := dependencies
		DeferCleanup(func() { dependencies = previous })
		dependencies.AppStore = store
		dependencies.Logger = log.NewLogger(log.Args{})
		cmd := getVersionMetadataCmd()
		cmd.SetArgs(append(args, "--external-version-id", "876660716"))
		Expect(cmd.Execute()).To(Succeed())
		Expect(store.input.Platform).To(Equal(platform))
		Expect(store.input.VersionID).To(Equal("876660716"))
		Expect(store.input.App.ID).To(Equal(int64(42)))
		Expect(store.lookupCalled).To(Equal(lookup))
		if lookup {
			Expect(store.lookupInput.Platform).To(Equal(platform))
		}
	},
		Entry("Mac bundle", []string{"-b", "com.example.mac", "--platform", "macos"}, appstore.PlatformMacOS, true),
		Entry("Mac ID alias", []string{"-i", "42", "--platform", "mac"}, appstore.PlatformMacOS, false),
		Entry("default", []string{"-i", "42"}, appstore.Platform(""), false),
	)
	It("rejects unknown as a filter", func() {
		cmd := getVersionMetadataCmd()
		cmd.SetArgs([]string{"-i", "42", "--external-version-id", "123", "--platform", "unknown"})
		Expect(cmd.Execute()).To(MatchError(`invalid platform "unknown"`))
	})

	It("reuses the account throughout get-version-metadata retries", func() {
		account := appstore.Account{
			Email:         "user@example.com",
			Password:      "password",
			PasswordToken: "expired-token",
			StoreFront:    "143441",
		}
		refreshedAccount := account
		refreshedAccount.PasswordToken = "refreshed-token"
		store := &fakeVersionMetadataAppStore{
			fakeListVersionsAppStore: fakeListVersionsAppStore{
				account:      account,
				loginAccount: refreshedAccount,
			},
			metadataErrors: []error{appstore.ErrPasswordTokenExpired, nil},
		}
		previous := dependencies
		DeferCleanup(func() { dependencies = previous })
		dependencies.AppStore = store
		dependencies.Logger = log.NewLogger(log.Args{})

		cmd := getVersionMetadataCmd()
		cmd.SetArgs([]string{"-b", "com.example.app", "--external-version-id", "876660716"})

		Expect(cmd.Execute()).To(Succeed())
		Expect(store.accountInfoCalls).To(Equal(1))
		Expect(store.loginInputs).To(Equal([]appstore.LoginInput{{Email: account.Email, Password: account.Password}}))
		Expect(store.lookupInputs).To(HaveLen(2))
		Expect(store.lookupInputs[0].Account).To(Equal(account))
		Expect(store.lookupInputs[1].Account).To(Equal(refreshedAccount))
		Expect(store.metadataInputs).To(HaveLen(2))
		Expect(store.metadataInputs[0].Account).To(Equal(account))
		Expect(store.metadataInputs[1].Account).To(Equal(refreshedAccount))
	})

	It("returns an account read error before retrieving version metadata", func() {
		store := &fakeVersionMetadataAppStore{
			fakeListVersionsAppStore: fakeListVersionsAppStore{
				accountInfoError: errors.New("account unavailable"),
			},
		}
		previous := dependencies
		DeferCleanup(func() { dependencies = previous })
		dependencies.AppStore = store

		cmd := getVersionMetadataCmd()
		cmd.SetArgs([]string{"-i", "42", "--external-version-id", "876660716"})

		Expect(cmd.Execute()).To(MatchError(store.accountInfoError))
		Expect(store.accountInfoCalls).To(Equal(1))
		Expect(store.loginInputs).To(BeEmpty())
		Expect(store.lookupInputs).To(BeEmpty())
		Expect(store.metadataInputs).To(BeEmpty())
	})
})

type fakeVersionMetadataAppStore struct {
	fakeListVersionsAppStore
	input          appstore.GetVersionMetadataInput
	metadataErrors []error
	metadataInputs []appstore.GetVersionMetadataInput
}

func (s *fakeVersionMetadataAppStore) GetVersionMetadata(input appstore.GetVersionMetadataInput) (appstore.GetVersionMetadataOutput, error) {
	s.input = input
	s.metadataInputs = append(s.metadataInputs, input)

	index := len(s.metadataInputs) - 1

	if index < len(s.metadataErrors) && s.metadataErrors[index] != nil {
		return appstore.GetVersionMetadataOutput{}, s.metadataErrors[index]
	}

	return appstore.GetVersionMetadataOutput{}, nil
}
