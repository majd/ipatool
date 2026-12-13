package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/majd/ipatool/v2/pkg/appstore"
	"github.com/majd/ipatool/v2/pkg/log"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Login command", func() {
	var store *fakeLoginAppStore

	BeforeEach(func() {
		previousDependencies := dependencies
		DeferCleanup(func() { dependencies = previousDependencies })
		store = &fakeLoginAppStore{}
		dependencies.AppStore = store
		dependencies.Logger = log.NewLogger(log.Args{})
	})

	DescribeTable("requires credentials in non-interactive mode", func(args []string, message string) {
		cmd := loginCmd()
		cmd.SetContext(context.WithValue(context.Background(), interactiveKey, false))
		cmd.SetArgs(args)

		Expect(cmd.Execute()).To(MatchError(message))
		Expect(store.loginCalls).To(BeZero())
	},
		Entry("missing Apple ID", []string{"--password", "secret"}, "an Apple ID is required when not running in interactive mode; use the \"--email\" flag"),
		Entry("missing password", []string{"--email", "user@example.com"}, "password is required when not running in interactive mode; use the \"--password\" flag"),
	)

	DescribeTable("uses supplied credentials", func(interactive bool, appleID string) {
		cmd := loginCmd()
		cmd.SetContext(context.WithValue(context.Background(), interactiveKey, interactive))
		cmd.SetArgs([]string{"--email", appleID, "--password", "secret"})

		Expect(cmd.Execute()).To(Succeed())
		Expect(store.loginCalls).To(Equal(1))
		Expect(store.input).To(Equal(appstore.LoginInput{Email: appleID, Password: "secret"}))
	},
		Entry("interactive email", true, "user@example.com"),
		Entry("non-interactive email", false, "user@example.com"),
		Entry("interactive Chinese phone number", true, "+8613912345678"),
		Entry("non-interactive Chinese phone number", false, "+8613912345678"),
		Entry("interactive Indian phone number", true, "9123456789"),
		Entry("non-interactive Indian phone number", false, "9123456789"),
	)

	DescribeTable("prompts for an Apple ID", func(input, appleID, message string) {
		dir := GinkgoT().TempDir()
		inputPath := filepath.Join(dir, "stdin")
		Expect(os.WriteFile(inputPath, []byte(input), 0o600)).To(Succeed())
		stdin, err := os.Open(inputPath)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(stdin.Close)
		stderr, err := os.Create(filepath.Join(dir, "stderr"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(stderr.Close)

		previousStdin, previousStderr := os.Stdin, os.Stderr
		os.Stdin, os.Stderr = stdin, stderr
		DeferCleanup(func() { os.Stdin, os.Stderr = previousStdin, previousStderr })

		cmd := loginCmd()
		cmd.SetContext(context.WithValue(context.Background(), interactiveKey, true))
		cmd.SetArgs([]string{"--password", "secret"})
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true

		err = cmd.Execute()
		if message == "" {
			Expect(err).NotTo(HaveOccurred())
			Expect(store.loginCalls).To(Equal(1))
			Expect(store.input).To(Equal(appstore.LoginInput{Email: appleID, Password: "secret"}))
		} else {
			Expect(err).To(MatchError(message))
			Expect(store.loginCalls).To(BeZero())
		}

		prompt, err := os.ReadFile(stderr.Name())
		Expect(err).NotTo(HaveOccurred())
		Expect(string(prompt)).To(Equal("enter Apple ID (email address or phone number): "))
	},
		Entry("reads email without requiring a terminal", "user@example.com\n", "user@example.com", ""),
		Entry("reads a phone number without requiring a terminal", "+91 91234-56789\n", "+91 91234-56789", ""),
		Entry("reports input errors", "", "", "failed to read Apple ID: failed to read input: EOF"),
	)

	Describe("2FA code handling", func() {
		setupPromptStreams := func(input string) *os.File {
			dir := GinkgoT().TempDir()
			inputPath := filepath.Join(dir, "stdin")
			Expect(os.WriteFile(inputPath, []byte(input), 0o600)).To(Succeed())

			stdin, err := os.Open(inputPath)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(stdin.Close)

			stderr, err := os.Create(filepath.Join(dir, "stderr"))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(stderr.Close)

			previousStdin, previousStderr := os.Stdin, os.Stderr
			os.Stdin, os.Stderr = stdin, stderr
			DeferCleanup(func() { os.Stdin, os.Stderr = previousStdin, previousStderr })

			return stderr
		}

		It("allows three 2FA code attempts interactively after a challenge", func() {
			stderr := setupPromptStreams("111111\n222222\n333333\n")
			store.loginErrors = []error{
				appstore.ErrAuthCodeRequired,
				appstore.ErrInvalidAuthCode,
				appstore.ErrInvalidCredentials,
				nil,
			}

			cmd := loginCmd()
			cmd.SetContext(context.WithValue(context.Background(), interactiveKey, true))
			cmd.SetArgs([]string{"--email", "user@example.com", "--password", "secret"})
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true

			Expect(cmd.Execute()).To(Succeed())
			Expect(store.loginCalls).To(Equal(4))
			Expect(store.inputs).To(Equal([]appstore.LoginInput{
				{Email: "user@example.com", Password: "secret", AuthCode: ""},
				{Email: "user@example.com", Password: "secret", AuthCode: "111111"},
				{Email: "user@example.com", Password: "secret", AuthCode: "222222"},
				{Email: "user@example.com", Password: "secret", AuthCode: "333333"},
			}))

			prompt, err := os.ReadFile(stderr.Name())
			Expect(err).NotTo(HaveOccurred())
			Expect(string(prompt)).To(Equal("enter 2FA code: invalid 2FA code, please try again: invalid 2FA code, please try again: "))
		})

		It("stops after three failed 2FA code entries", func() {
			stderr := setupPromptStreams("111111\n222222\n333333\n444444\n")
			store.loginErrors = []error{
				appstore.ErrAuthCodeRequired,
				appstore.ErrInvalidAuthCode,
				appstore.ErrInvalidAuthCode,
				appstore.ErrInvalidAuthCode,
			}

			cmd := loginCmd()
			cmd.SetContext(context.WithValue(context.Background(), interactiveKey, true))
			cmd.SetArgs([]string{"--email", "user@example.com", "--password", "secret"})
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true

			err := cmd.Execute()
			Expect(errors.Is(err, appstore.ErrInvalidAuthCode)).To(BeTrue())
			Expect(store.loginCalls).To(Equal(4))

			prompt, readErr := os.ReadFile(stderr.Name())
			Expect(readErr).NotTo(HaveOccurred())
			Expect(string(prompt)).To(Equal("enter 2FA code: invalid 2FA code, please try again: invalid 2FA code, please try again: "))
		})

		It("re-prompts interactively when a supplied --auth-code is invalid", func() {
			stderr := setupPromptStreams("222222\n333333\n")
			store.loginErrors = []error{
				appstore.ErrInvalidAuthCode,
				appstore.ErrInvalidAuthCode,
				nil,
			}

			cmd := loginCmd()
			cmd.SetContext(context.WithValue(context.Background(), interactiveKey, true))
			cmd.SetArgs([]string{"--email", "user@example.com", "--password", "secret", "--auth-code", "111111"})
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true

			Expect(cmd.Execute()).To(Succeed())
			Expect(store.loginCalls).To(Equal(3))
			Expect(store.inputs).To(Equal([]appstore.LoginInput{
				{Email: "user@example.com", Password: "secret", AuthCode: "111111"},
				{Email: "user@example.com", Password: "secret", AuthCode: "222222"},
				{Email: "user@example.com", Password: "secret", AuthCode: "333333"},
			}))

			prompt, err := os.ReadFile(stderr.Name())
			Expect(err).NotTo(HaveOccurred())
			Expect(string(prompt)).To(Equal("invalid 2FA code, please try again: invalid 2FA code, please try again: "))
		})

		DescribeTable("does not re-prompt for a 2FA code on invalid credentials before a challenge", func(args []string) {
			stderr := setupPromptStreams("123456\n")
			store.loginErrors = []error{appstore.ErrInvalidCredentials}

			cmd := loginCmd()
			cmd.SetContext(context.WithValue(context.Background(), interactiveKey, true))
			cmd.SetArgs(args)
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true

			err := cmd.Execute()
			Expect(errors.Is(err, appstore.ErrInvalidCredentials)).To(BeTrue())
			Expect(store.loginCalls).To(Equal(1))

			prompt, readErr := os.ReadFile(stderr.Name())
			Expect(readErr).NotTo(HaveOccurred())
			Expect(string(prompt)).To(BeEmpty())
		},
			Entry("without auth code", []string{"--email", "user@example.com", "--password", "wrong"}),
			Entry("with supplied auth code", []string{"--email", "user@example.com", "--password", "wrong", "--auth-code", "111111"}),
		)

		It("returns an error in non-interactive mode when the auth code is invalid", func() {
			store.loginErrors = []error{appstore.ErrInvalidAuthCode}

			cmd := loginCmd()
			cmd.SetContext(context.WithValue(context.Background(), interactiveKey, false))
			cmd.SetArgs([]string{"--email", "user@example.com", "--password", "secret", "--auth-code", "111111"})
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true

			err := cmd.Execute()
			Expect(errors.Is(err, appstore.ErrInvalidAuthCode)).To(BeTrue())
			Expect(store.loginCalls).To(Equal(1))
		})

		It("exits without error in non-interactive mode when a 2FA code is requested", func() {
			store.loginErrors = []error{appstore.ErrAuthCodeRequired}

			cmd := loginCmd()
			cmd.SetContext(context.WithValue(context.Background(), interactiveKey, false))
			cmd.SetArgs([]string{"--email", "user@example.com", "--password", "secret"})
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true

			Expect(cmd.Execute()).To(Succeed())
			Expect(store.loginCalls).To(Equal(1))
		})

		It("reports read errors during 2FA re-prompting", func() {
			setupPromptStreams("")
			store.loginErrors = []error{appstore.ErrAuthCodeRequired}

			cmd := loginCmd()
			cmd.SetContext(context.WithValue(context.Background(), interactiveKey, true))
			cmd.SetArgs([]string{"--email", "user@example.com", "--password", "secret"})
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true

			Expect(cmd.Execute()).To(MatchError("failed to read auth code: failed to read input: EOF"))
			Expect(store.loginCalls).To(Equal(1))
		})
	})
})

type fakeLoginAppStore struct {
	appstore.AppStore
	input       appstore.LoginInput
	inputs      []appstore.LoginInput
	loginCalls  int
	loginErrors []error
}

func (f *fakeLoginAppStore) Login(input appstore.LoginInput) (appstore.LoginOutput, error) {
	f.input = input
	f.inputs = append(f.inputs, input)
	call := f.loginCalls
	f.loginCalls++

	if call < len(f.loginErrors) && f.loginErrors[call] != nil {
		return appstore.LoginOutput{}, f.loginErrors[call]
	}

	return appstore.LoginOutput{}, nil
}
